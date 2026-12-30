// Two copies of one RTP stream become one (SMPTE ST 2022-7). Whatever is
// missing on one path is taken from the other. The copies may be 10 ms apart
// (class A), so a gap waits a little longer than that before it is given up.
// Nothing here looks at a clock or a socket: the caller tells the time.
#include "bridge.h"
#include <stdlib.h>
#include <string.h>

enum { SLOT = 1600 };
#define RESTART (50 * SEC / 1000) // nothing fits for so long: the sender started anew
#define COPY (100 * SEC / 1000)   // a packet that comes again later than this is another one with the same number

typedef struct {
    int64_t at;    // when the first copy came
    uint16_t len;  // 0: empty, or handed on already
    uint16_t seq;
    int8_t path;   // the first copy came from here, -1: never used
} place_t;

struct merge {
    int slots;
    int pt[2];
    uint8_t (*data)[SLOT];
    place_t *place;
    merge_out_t out;
    bool started;
    uint32_t ssrc;
    uint16_t next;    // the packet that has its turn
    uint16_t first;   // the first one that waits, when there are any
    int waiting;
    int64_t accepted; // when a packet was new the last time
    int strange;      // since then: packets from before, of which there was no copy
    struct {
        bool on;
        uint16_t high; // the newest that came over this path
    } track[2];
    merge_stats_t stats;
};

merge_t *merge_open(int slots, const int pt[2], merge_out_t out) {
    merge_t *m = calloc(1, sizeof *m);
    if (!m) return NULL;
    m->slots = slots;
    memcpy(m->pt, pt, sizeof m->pt);
    m->out = out;
    m->data = calloc((size_t)slots, SLOT);
    m->place = calloc((size_t)slots, sizeof *m->place);
    if (!m->data || !m->place) { merge_close(m); return NULL; }
    for (int i = 0; i < slots; i++) m->place[i].path = -1;
    return m;
}

void merge_close(merge_t *m) {
    if (!m) return;
    free(m->data);
    free(m->place);
    free(m);
}

// Hands on everything whose turn it is.
static void drain(merge_t *m) {
    bool moved = false;
    for (;; m->next++) {
        int i = m->next % m->slots;
        if (!m->waiting || !m->place[i].len) break;
        int len = m->place[i].len;
        m->place[i].len = 0;
        m->waiting--;
        moved = true;
        m->out.give(m->out.ctx, m->data[i], len);
    }
    if (moved && m->waiting)
        for (m->first = m->next; !m->place[m->first % m->slots].len;) m->first++;
}

// Gives up what is missing before the first packet that waits.
static void skip(merge_t *m) {
    m->out.lost(m->out.ctx, (uint16_t)(m->first - m->next));
    m->next = m->first;
    drain(m);
}

void merge_tick(merge_t *m, int64_t now) {
    while (m->waiting && now - m->place[m->first % m->slots].at >= MERGE_WAIT) skip(m);
}

bool merge_waits(const merge_t *m) { return m->waiting > 0; }
bool merge_stream(const merge_t *m, uint32_t *ssrc) {
    *ssrc = m->ssrc;
    return m->started;
}

merge_stats_t *merge_stats(merge_t *m) { return &m->stats; }

// Counts what a path lost by itself; a late packet was counted before.
// quiet: nothing came for a while, so an earlier number is a new place.
static void count(merge_t *m, int path, uint16_t seq, bool quiet) {
    int d = (int16_t)(seq - m->track[path].high);
    if (d < 0 && quiet) m->track[path].on = false;
    if (m->track[path].on && d > -m->slots && d < m->slots) {
        if (d > 1) atomic_fetch_add(&m->stats.lost[path], d - 1);
        else if (d < 0 && atomic_load(&m->stats.lost[path]) > 0) atomic_fetch_sub(&m->stats.lost[path], 1);
        if (d <= 0) return;
    }
    m->track[path].on = true;
    m->track[path].high = seq;
}

// The second copy of a packet: how much later did it come? False: it is none.
static bool compare(merge_t *m, int path, uint16_t seq, int64_t now) {
    const place_t *p = &m->place[seq % m->slots];
    long long apart = now - p->at;
    if (p->path < 0 || p->seq != seq || apart >= COPY) return false;
    if (p->path == path) return true;
    atomic_fetch_add(&m->stats.pairs, 1);
    atomic_fetch_add(&m->stats.apart, apart);
    if (apart >= MERGE_WAIT) atomic_fetch_add(&m->stats.late, 1);
    return true;
}

static void restart(merge_t *m, uint32_t ssrc, uint16_t seq) {
    while (m->waiting) skip(m);
    if (m->started) m->out.restart(m->out.ctx, ssrc);
    for (int i = 0; i < m->slots; i++) m->place[i].path = -1;
    m->track[0].on = m->track[1].on = false;
    m->started = true;
    m->ssrc = ssrc;
    m->next = seq;
    m->strange = 0;
}

void merge_in(merge_t *m, int path, const uint8_t *b, int len, int64_t now) {
    if (len < 12 || len > SLOT || b[0] >> 6 != 2 || (b[1] & 0x7f) != m->pt[path]) return;
    uint32_t ssrc = get32(b + 8);
    uint16_t seq = (uint16_t)get16(b + 2);
    bool quiet = now - atomic_exchange(&m->stats.heard[path], now) >= RESTART;
    // After a new start of the sender old packets can still be on the slower
    // path, so neither another sender nor another place counts while packets fit.
    bool silent = now - m->accepted >= RESTART;
    if (!m->started) restart(m, ssrc, seq);
    else if (ssrc != m->ssrc) {
        if (!silent) { atomic_fetch_add(&m->stats.foreign, 1); return; }
        restart(m, ssrc, seq);
    }
    atomic_fetch_add(&m->stats.received[path], 1);
    count(m, path, seq, quiet);
    int d = (int16_t)(seq - m->next);
    if (d < 0 && d > -m->slots) {
        if (compare(m, path, seq, now)) m->strange = 0;
        else {
            m->strange++;
            atomic_fetch_add(&m->stats.missed, 1);
        }
    }
    // Whatever it was before, these are no copies: after a second, or when many come and nothing else does.
    bool gone = d < 0 && (now - m->accepted >= SEC || (silent && m->strange >= 20));
    if (gone || d <= -m->slots || (d >= m->slots && (!m->waiting || d >= 2 * m->slots))) {
        if (!silent) return;
        if (d > 0) m->out.lost(m->out.ctx, d);
        restart(m, ssrc, seq);
        count(m, path, seq, false);
        d = 0;
    }
    if (d < 0) return; // the other path had it, or it is too late
    while (d >= m->slots && m->waiting) { // more than fits: the oldest gaps are given up early
        skip(m);
        d = (int16_t)(seq - m->next);
    }
    if (d < 0 || d >= m->slots) return;
    int i = seq % m->slots;
    place_t *p = &m->place[i];
    if (p->len) { (void)compare(m, path, seq, now); return; }
    memcpy(m->data[i], b, (size_t)len);
    *p = (place_t){.at = now, .len = (uint16_t)len, .seq = seq, .path = (int8_t)path};
    m->accepted = now;
    m->strange = 0;
    if (!m->waiting++ || d < (int16_t)(m->first - m->next)) m->first = seq;
    drain(m); // no merge_tick: what is missing may be waiting in the socket of the other path
}
