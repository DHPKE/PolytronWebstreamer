// Sending: FFmpeg's pictures and sound become RTP streams that follow the
// internal clock. The clock sets the pace, not the source: a picture goes out
// at every tick of the picture rate, and the source is fitted in by
// repeating or leaving out a picture, or single sound samples.
#define _GNU_SOURCE
#include "bridge.h"
#include <errno.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/random.h>
#include <sys/socket.h>
#include <unistd.h>

// FRAMES: sources bring pictures in lumps, up to half a second when their sound
// is silent, because silence takes so little room in MPEG-TS. Slots further back
// take no memory until they are needed.
enum { STALL = 15, FRAMES = 48, CODED = 6, TICKS = 16, BURST = 16 };
#define COPY_LATER (SEC / 10000) // see send_picture
// Payload of a full JPEG XS packet: a multiple of 8 (TR-08), and with the UDP,
// RTP and payload headers at most 1,460 bytes (ST 2110-10).
static size_t packet_room = 1432, raw_room = 1460 - 8 - 12 - 2 - 12; // see also run_send

static struct {
    net_t net;
    video_t v;
    audio_t a;
    data_t d;
    bool has_video, has_audio, has_data, coded; // coded: H.264 or H.265
    char cname[64];
    int video_fd, audio_fd, burst_fd, data_fd; // pipes from FFmpeg
    bursts_t bursts;
    atomic_llong frames, repeated, dropped, late, silent;
    _Atomic double last_input;
} tx;

// ---- the time line ----

// FFmpeg delivers picture k and sample j of one source that starts at 0, so
// both have a media time: k / rate and j / 48000. One line maps the internal
// clock to media time for both, which keeps lips and sound together. The line
// is moved so that the latest input still arrives TARGET before it is needed.
#define TARGET (30 * SEC / 1000)
static struct {
    pthread_mutex_t m;
    bool on;
    unsigned generation;
    int64_t base; // clock value at which media time 0 plays
    int64_t worst, since, began;
    int bad; // seconds in a row in which it was far off
} tl = {.m = PTHREAD_MUTEX_INITIALIZER};

// Input up to this media time is here; it is needed 'lead' before it plays.
static void arrived(int64_t media, int64_t lead) {
    unsigned generation = clock_generation(); // before the time: a step between the two counts as a step then
    int64_t t = clock_tai();
    pthread_mutex_lock(&tl.m);
    if (!tl.on || tl.generation != generation) {
        tl.on = true;
        tl.generation = generation;
        tl.base = t - media + lead + 2 * TARGET;
        tl.worst = INT64_MAX;
        tl.since = tl.began = t;
        tl.bad = 0;
    }
    int64_t slack = tl.base + media - t - lead;
    if (slack < tl.worst) tl.worst = slack;
    bool settling = t - tl.began < 4 * SEC; // FFmpeg starts unevenly: find the place quickly
    if (t - tl.since >= (settling ? SEC / 4 : SEC)) {
        int64_t error = tl.worst - TARGET;
        // More delay than needed also takes room in the picture buffer.
        bool far = tl.worst < 0 || error > (settling ? SEC / 50 : SEC / 12);
        tl.bad = far ? tl.bad + 1 : 0;
        if (tl.bad >= (settling ? 1 : 2)) { // one jump instead of a long time with gaps or delay
            tl.base -= error;
            tl.bad = 0;
        } else if (error > SEC / 200) {
            tl.base -= SEC / 2000; // half a millisecond per second: not audible
        } else if (error < -TARGET / 2) {
            tl.base += SEC / 500; // nearly too late: four times as fast, still not audible
        } else if (error < -SEC / 200) {
            tl.base += SEC / 2000;
        }
        tl.worst = INT64_MAX;
        tl.since = t;
    }
    pthread_mutex_unlock(&tl.m);
}

static bool media_at(int64_t tai, int64_t *media) {
    pthread_mutex_lock(&tl.m);
    bool on = tl.on && tl.generation == clock_generation();
    *media = tai - tl.base;
    pthread_mutex_unlock(&tl.m);
    return on;
}

// ---- packets ----

typedef struct {
    int fd, report_fd, fec_fd; // -1: closed, see mend
    path_t path;
    bool broken;
    int64_t tried;
    atomic_llong errors;
    atomic_bool works;
    long long told; // errors at the last report, see tell_paths
} way_t;

typedef struct {
    kind_t kind;
    way_t way[2];
    atomic_int ways; // 0: the stream is off
    int dscp;
    bool on;
    target_t place;          // as the server wants it; turning.m is held for this and 'key'
    pep_t *key;             // for it, 'pep' of the stream until this thread has taken it over
    atomic_uint asked;      // counts the changes
    unsigned taken;         // of them
    atomic_bool wanted;     // on, for those who prepare what is sent
    atomic_llong total;     // packets since it was switched on
    uint32_t ssrc;
    uint16_t seq;
    uint32_t high; // the upper half of the raw format's long sequence number
    uint32_t packets, octets;
    double level;       // of the leaky bucket, see send_picture
    int64_t level_time;
    double cost; // of a packet, in nanoseconds
    uint8_t block[160], changes;
    size_t block_len;
    fec_tx_t *fec; // NULL: without error correction
    bool each;     // which sends every packet twice
} stream_t;
static stream_t vs = {.kind = VIDEO}, as = {.kind = AUDIO}, ds = {.kind = DATA};

static pep_t **pep_of(const stream_t *s) { return s->kind == VIDEO ? &tx.v.pep : s->kind == AUDIO ? &tx.a.pep : &tx.d.pep; }

static bool open_way(way_t *w, int dscp, bool fec, bool quiet) {
    w->fd = open_sender(&tx.net, &w->path, 0, dscp, quiet);
    w->report_fd = w->fd < 0 && quiet ? -1 : open_sender(&tx.net, &w->path, 1, dscp, quiet);
    w->fec_fd = !fec || w->report_fd < 0 ? -1 : open_sender(&tx.net, &w->path, 2, dscp, quiet);
    return w->fd >= 0 && w->report_fd >= 0 && (w->fec_fd >= 0 || !fec);
}

// Opens the paths of a stream; what works is enough.
static bool open_ways(stream_t *s, const path_t *path, int paths) {
    bool any = false;
    atomic_store(&s->ways, paths);
    for (int k = 0; k < paths; k++) {
        way_t *w = &s->way[k];
        w->path = path[k];
        bool ok = open_way(w, s->dscp, s->fec, tx.net.two);
        int why = errno;
        w->broken = !ok;
        w->tried = mono();
        atomic_store(&w->works, ok);
        atomic_store(&w->errors, 0);
        any |= ok;
        errno = why;
    }
    return any;
}

static bool open_stream(stream_t *s, const path_t *path, int paths, int dscp) {
    uint32_t r[2];
    if (getrandom(r, sizeof r, 0) != sizeof r) return false;
    s->ssrc = r[0];
    s->seq = (uint16_t)r[1];
    s->dscp = dscp;
    s->place = tx.net.place[s->kind];
    s->key = *pep_of(s);
    s->on = s->place.on;
    atomic_store(&s->wanted, s->on);
    return s->on && open_ways(s, path, paths);
}

static void close_way(way_t *w) {
    if (w->fd >= 0) close(w->fd);
    if (w->report_fd >= 0) close(w->report_fd);
    if (w->fec_fd >= 0) close(w->fec_fd);
}

// With two ports, opens a path that fails again, once a second. The thread that
// sends does it, so nobody else has the descriptors.
static void mend(stream_t *s) {
    if (!tx.net.two) return;
    int64_t t = mono();
    for (int k = 0; k < s->ways; k++) {
        way_t *w = &s->way[k];
        if (!w->broken || t - w->tried < SEC) continue;
        w->tried = t;
        close_way(w);
        w->broken = !open_way(w, s->dscp, s->fec, true);
        if (w->broken) atomic_store(&w->works, false);
    }
}

static void failed(way_t *w, int packets) {
    if (errno != EAGAIN && errno != ENOBUFS) { // more than a full buffer
        w->broken = true;
        atomic_store(&w->works, false);
    }
    atomic_fetch_add(&w->errors, packets);
}

// Sends the same packets on every path. With two, no path may hold up the
// other: what does not fit into its buffer is left out there.
// fec: they are those of the error correction.
static void transmit(stream_t *s, struct mmsghdr *m, int n, bool fec) {
    if (!tx.net.two) {
        for (int sent = 0; sent < n;) {
            int r = sendmmsg(fec ? s->way[0].fec_fd : s->way[0].fd, m + sent, (unsigned)(n - sent), 0);
            if (r > 0) { sent += r; continue; }
            if (errno == EINTR) continue;
            atomic_fetch_add(&s->way[0].errors, 1); // a cable pulled: the clock goes on
            sent++;
        }
        return;
    }
    for (int k = 0; k < s->ways; k++) {
        way_t *w = &s->way[k];
        if (w->broken) continue;
        for (int sent = 0; sent < n;) {
            int r = sendmmsg(fec ? w->fec_fd : w->fd, m + sent, (unsigned)(n - sent), MSG_DONTWAIT);
            if (r > 0) { sent += r; continue; }
            if (errno == EINTR) continue;
            failed(w, n - sent);
            break;
        }
        if (!w->broken) atomic_store(&w->works, true);
    }
}

// Sends what is due of the error correction once 'sent' packets of the picture are out.
static void correct(stream_t *s, int sent) {
    for (int after; (after = fec_tx_after(s->fec)) >= 0 && after <= sent;) {
        struct iovec io = fec_tx_take(s->fec);
        struct mmsghdr m = {.msg_hdr = {.msg_iov = &io, .msg_iovlen = 1}};
        transmit(s, &m, 1, true);
    }
}

// Sends a packet of a stream that has only a few, and its copy a moment later.
static void send_one(stream_t *s, struct iovec io, int64_t later) {
    struct mmsghdr m = {.msg_hdr = {.msg_iov = &io, .msg_iovlen = 1}};
    transmit(s, &m, 1, false);
    s->packets++;
    if (!s->fec) return;
    fec_tx_add(s->fec, &io, 1);
    sleep_until(clock_tai() + (later > COPY_LATER ? later : COPY_LATER));
    correct(s, 1);
    fec_tx_end(s->fec);
}

static void rtp_head(uint8_t *h, int pt, uint32_t ssrc) {
    h[0] = 0x80;
    h[1] = (uint8_t)pt;
    put32(h + 8, ssrc);
}

static void send_report(stream_t *s, int64_t tai, uint32_t rtp) {
    uint8_t b[512];
    size_t n = build_report(b, s->ssrc, tai, rtp, s->packets, s->octets, s->block, s->block_len, s->changes, tx.cname);
    mend(s);
    for (int k = 0; k < s->ways; k++) {
        way_t *w = &s->way[k];
        if (w->broken) continue;
        if (send(w->report_fd, b, n, tx.net.two ? MSG_DONTWAIT : 0) >= 0) continue;
        if (tx.net.two) failed(w, 1);
        else atomic_fetch_add(&w->errors, 1);
    }
}

// ---- switched or moved while it runs ----

// Only the stream that changes notices: the thread that sends it takes over
// what the server wants, between two pictures or packets.
static pthread_mutex_t turning = PTHREAD_MUTEX_INITIALIZER;

// Asks for it. Runs in the thread that reads the file. False: the key file is
// not there. The server has replaced it already and will say so in a moment.
static bool turn(stream_t *s, const target_t *to) {
    if (!*to->key != !s->key) { complain("the encryption of a stream cannot be switched while it runs"); _exit(1); }
    pep_t *key = s->key;
    if (*to->key && strcmp(to->key, s->place.key) && access(to->key, F_OK)) return false;
    if (strcmp(to->key, s->place.key) && !(key = pep_open(to->key, true))) _exit(1); // nothing goes out without the right key
    pthread_mutex_lock(&turning);
    if (key != s->key && s->key != *pep_of(s)) pep_close(s->key); // it was never used
    s->key = key;
    s->place = *to;
    atomic_fetch_add(&s->asked, 1);
    atomic_store(&s->wanted, to->on);
    pthread_mutex_unlock(&turning);
    return true;
}

static bool turned(const stream_t *s) { return atomic_load(&s->asked) != s->taken; }
static void describe(stream_t *s);

// Returns whether receivers have to begin anew.
static bool take_over(stream_t *s) {
    if (!turned(s)) return false;
    pep_t **pep = pep_of(s), *old = NULL;
    path_t path[2] = {0};
    int paths = 0;
    pthread_mutex_lock(&turning);
    target_t to = s->place;
    s->taken = atomic_load(&s->asked);
    if (s->key != *pep) {
        old = *pep;
        *pep = s->key;
    }
    pthread_mutex_unlock(&turning);
    for (int k = 0; k < 2; k++)
        if (to.on && to.to[k].sin_port) path[paths++] = (path_t){.to = to.to[k], .ifaddr = tx.net.port[k]};
    bool stays = false; // a path does: those who receive it notice nothing
    for (int k = 0; k < paths; k++)
        for (int j = 0; j < s->ways; j++)
            stays |= path[k].ifaddr.s_addr == s->way[j].path.ifaddr.s_addr && !memcmp(&path[k].to, &s->way[j].path.to, sizeof path[k].to);
    bool anew = to.on && (old || !stays);
    for (int k = 0; k < s->ways; k++) close_way(&s->way[k]);
    if (old) {
        pep_close(old);
        describe(s);
        s->changes++;
    }
    if (s->fec) fec_tx_drop(s->fec);
    if (to.on != s->on) atomic_store(&s->total, 0);
    s->on = to.on;
    if (!s->on) atomic_store(&s->ways, 0);
    else if (!open_ways(s, path, paths) && !tx.net.two) _exit(1); // open_sender has said why
    return anew;
}

// How a picture is cut into packets. The size of a picture never changes, so
// this is worked out once.
static packet_t *cut_jxs(size_t size, int *count) {
    int n = (int)((size + packet_room - 1) / packet_room);
    packet_t *p = calloc((size_t)n, sizeof *p);
    if (!p) return NULL;
    for (int i = 0; i < n; i++) {
        p[i].head_len = 16;
        p[i].at = (uint32_t)((size_t)i * packet_room);
        p[i].len = (uint16_t)(i == n - 1 ? size - p[i].at : packet_room);
        // RFC 9134 section 4.3: T=1, K=0, L on the last packet, I=0, frame counter (later), SEP and P counter.
        put32(p[i].head + 12, 0x80000000u | (i == n - 1 ? 1u << 29 : 0) | (uint32_t)(i / 2048) << 11 | (uint32_t)(i % 2048));
    }
    *count = n;
    return p;
}

// ST 2110-20 general packing mode: lines follow each other without gaps, and
// a packet holds parts of up to two of them.
static packet_t *cut_raw(const video_t *v, int *count) {
    int group = strcmp(v->sampling, "RGB") == 0 ? 3 : 5, pixels = group == 3 ? 1 : 2;
    int line = v->w / pixels * group, room = (int)raw_room / group * group;
    size_t size = (size_t)line * v->h, at = 0;
    packet_t *p = calloc(size / (size_t)(room < line ? room : line) + (size_t)v->h + 1, sizeof *p);
    if (!p) return NULL;
    int n = 0;
    while (at < size) {
        packet_t *q = &p[n++];
        q->at = (uint32_t)at;
        int left = room, parts = 0;
        uint8_t *h = q->head + 14; // after the RTP header and the upper sequence number
        while (left > 0 && parts < 2 && at < size) {
            int row = (int)(at / (size_t)line), offset = (int)(at % (size_t)line), take = line - offset < left ? line - offset : left;
            if (parts) h[-2] |= 0x80; // the part before goes on with this one
            put16(h, (uint32_t)take);
            put16(h + 2, (uint32_t)row);
            put16(h + 4, (uint32_t)(offset / group * pixels));
            h += 6;
            parts++;
            left -= take;
            at += (size_t)take;
            q->len = (uint16_t)(q->len + take);
        }
        q->head_len = (uint8_t)(h - q->head);
    }
    *count = n;
    return p;
}

// Sends the packets of one picture spread over 'length' from 'start'. A
// leaky bucket as in ST 2110-21 (it empties 10 % faster than the average
// rate, and never holds more than 'depth') keeps to the limit for switches
// also when this thread wakes up late.
static void send_picture(stream_t *s, packet_t *p, int count, const uint8_t *data, uint32_t rtp, uint32_t frame,
                         bool raw, int64_t start, int64_t length, int64_t period) {
    const double depth = 14; // the limit is 16 or more (TR-10-1 section 8.1)
    double drain = (double)period / (count * 1.1), level = s->level;
    int64_t last = s->level_time;
    struct mmsghdr m[BURST];
    struct iovec io[BURST][2];
    static uint8_t sealed[BURST][1500];
    memset(m, 0, sizeof m);
    // A copy has to follow 0.1 ms behind its packet and before the next one, so
    // packets go one by one. Where that is too close they go in groups as usual.
    int more = s->each && length / count >= SEC / 6000 ? 0 : 5, i = 0;
    while (i < count) {
        int64_t t = clock_tai();
        if (last - t > SEC) last = t; // the clock jumped back
        if (t > last) {
            level -= (double)(t - last) / drain;
            if (level < 0) level = 0;
            last = t;
        }
        if (t - start > SEC || start - t > SEC) break; // the clock jumped
        int64_t due = t < start ? 0 : muldiv(t - start, count, length) + 1;
        int n = (int)(due > count ? count : due) - i;
        if (n > (int)(depth - level)) n = (int)(depth - level);
        if (n > BURST) n = BURST;
        if (s->fec && n > fec_tx_room(s->fec)) n = fec_tx_room(s->fec);
        if (n <= 0) {
            int next = i + more < count ? i + more : count - 1;
            int64_t wake = start + muldiv(next, length, count);
            if (wake <= t) wake = t + (int64_t)(4 * drain);
            sleep_until(wake);
            continue;
        }
        for (int k = 0; k < n; k++) {
            packet_t *q = &p[i + k];
            bool end = i + k == count - 1;
            q->head[1] = (uint8_t)(tx.v.pt | (end ? 0x80 : 0));
            put16(q->head + 2, s->seq);
            put32(q->head + 4, rtp);
            if (tx.coded) rtp_head(q->head, tx.v.pt | (end ? 0x80 : 0), s->ssrc);
            else if (raw) put16(q->head + 12, s->high);
            else { // the frame counter: five bits after T, K, L and I
                q->head[12] = (uint8_t)((q->head[12] & 0xf8) | (frame >> 2 & 7));
                q->head[13] = (uint8_t)((q->head[13] & 0x3f) | (frame & 3) << 6);
            }
            if (!++s->seq) s->high = (s->high + 1) & 0xffff;
            io[k][0] = (struct iovec){q->head, q->head_len};
            io[k][1] = (struct iovec){(void *)(data + q->at), q->len};
            m[k].msg_hdr.msg_iov = io[k];
            m[k].msg_hdr.msg_iovlen = 2;
            if (tx.v.pep) {
                // A full counter with every picture, and for H.264 and H.265 with every NAL unit.
                bool nal = tx.coded && (q->head_len == 12 || q->head[q->head_len - 1] & 0x80);
                size_t clear = pep_clear(tx.v.codec, tx.coded ? NULL : q->head + 12, q->head_len - 12);
                size_t size = pep_seal(tx.v.pep, i + k == 0 || nal, q->head, q->head_len, data + q->at, q->len, clear, sealed[k]);
                if (!size) { complain("the stream cannot be encrypted"); _exit(1); }
                io[k][0] = (struct iovec){sealed[k], size};
                m[k].msg_hdr.msg_iovlen = 1;
            }
            s->octets += (uint32_t)(q->head_len - 12 + q->len);
            if (s->fec) fec_tx_add(s->fec, io[k], m[k].msg_hdr.msg_iovlen);
        }
        transmit(s, m, n, false);
        s->packets += (uint32_t)n;
        // When sending took longer than usual, this thread was interrupted and
        // the packets left late: that time must not empty the bucket, or the
        // next ones would follow too soon. What is usual depends on the machine
        // (3 to 10 microseconds a packet); taken too low, a slow one would fall
        // behind with every picture.
        level += n;
        double took = (double)(clock_tai() - t) / n;
        if (s->cost < 1000) s->cost = 4000;
        s->cost += ((took < 2 * s->cost ? took : 2 * s->cost) - s->cost) / 64;
        int64_t lost = (int64_t)((took - 1.5 * s->cost) * n);
        if (lost > 0) last += lost;
        i += n;
        if (s->fec) {
            if (s->each) sleep_until(clock_tai() + COPY_LATER);
            correct(s, i);
        }
    }
    if (s->fec && i < count) fec_tx_drop(s->fec);
    else if (s->fec) { // the rest goes out as if the picture went on, but before the next one
        fec_tx_end(s->fec);
        for (int after; (after = fec_tx_after(s->fec)) >= 0; correct(s, after)) {
            int64_t t = start + muldiv(after, length, count), end = start + period * 97 / 100;
            sleep_until(t < end ? t : end);
        }
    }
    s->level = level;
    s->level_time = last;
    atomic_fetch_add(&s->total, count);
}

// ---- pictures ----

typedef struct {
    uint8_t *data;
    int64_t index; // -1: empty
    bool busy;
} frame_t;

typedef struct {
    uint8_t *data;
    int64_t index;     // of the picture inside, -1: empty
    int64_t last_tick; // the last tick that uses it
} coded_t;

static struct {
    pthread_mutex_t m;
    frame_t in[FRAMES];
    coded_t out[CODED];
    int tick_out[TICKS];
    int64_t tick[TICKS];
    int sending; // the slot on its way out
    atomic_llong lead; // the encoder starts this long before a picture's tick
    size_t size;
    packet_t *packets;
    int count;
} vid = {.m = PTHREAD_MUTEX_INITIALIZER, .sending = -1};

static int64_t tick_time(int64_t n) { return muldiv(n, SEC * (int64_t)tx.v.rd, tx.v.rn); }
static int64_t tick_after(int64_t tai) { return muldiv(tai, tx.v.rn, SEC * (int64_t)tx.v.rd) + 1; }

static void *read_video(void *arg) {
    (void)arg;
    size_t size = input_size(&tx.v);
    for (int64_t k = 0;; k++) {
        // An empty slot, or the oldest picture: when the encoder cannot
        // follow, old pictures go, and FFmpeg is never held up.
        pthread_mutex_lock(&vid.m);
        frame_t *f = NULL;
        for (int i = 0; i < FRAMES; i++)
            if (!vid.in[i].busy && (!f || vid.in[i].index < f->index)) f = &vid.in[i];
        f->index = -1;
        f->busy = true;
        pthread_mutex_unlock(&vid.m);
        bool ok = read_full(tx.video_fd, f->data, size);
        pthread_mutex_lock(&vid.m);
        f->index = ok ? k : -1;
        f->busy = false;
        pthread_mutex_unlock(&vid.m);
        if (!ok) break;
        atomic_fetch_add(&tx.frames, 1);
        atomic_store(&tx.last_input, now());
        // choose() may take a picture up to 3/4 of a period before its time.
        arrived(tick_time(k), vid.lead + tick_time(3) / 4);
    }
    stop_ffmpeg();
    return NULL;
}

static void pack_raw(const uint8_t *picture, uint16_t *planes, uint8_t *out) {
    size_t p = (size_t)tx.v.w * tx.v.h;
    if (strcmp(tx.v.sampling, "RGB") == 0) {
        const uint8_t *g = picture, *b = g + p, *r = b + p;
        for (size_t i = 0; i < p; i++) {
            out[3 * i] = r[i];
            out[3 * i + 1] = g[i];
            out[3 * i + 2] = b[i];
        }
        return;
    }
    const uint16_t *y = planes, *cb = y + p, *cr = cb + p / 2;
    to_422p10(picture, &tx.v, planes, planes + p, planes + p + p / 2);
    for (size_t i = 0; i < p / 2; i++, out += 5) { // Cb Y0 Cr Y1, 10 bit each
        uint32_t a = cb[i] & 0x3ff, b = y[2 * i] & 0x3ff, c = cr[i] & 0x3ff, d = y[2 * i + 1] & 0x3ff;
        out[0] = (uint8_t)(a >> 2);
        out[1] = (uint8_t)(a << 6 | b >> 4);
        out[2] = (uint8_t)(b << 4 | c >> 6);
        out[3] = (uint8_t)(c << 2 | d >> 8);
        out[4] = (uint8_t)d;
    }
}

static struct {
    bool raw;
    jxs_encoder *jxs;
    uint16_t *planes;
    size_t codestream;
    uint16_t ppih, plev;
} enc;

static bool encode(const uint8_t *picture, uint8_t *out) {
    if (enc.raw) {
        pack_raw(picture, enc.planes, out);
        return true;
    }
    size_t n = jxs_encode(enc.jxs, picture, out + JXS_BOXES, vid.size - JXS_BOXES);
    if (n != enc.codestream) return false; // constant bit rate: always the same
    jxs_boxes(out, &tx.v, n, enc.ppih, enc.plev);
    return true;
}

// Which picture belongs to a tick.
typedef struct {
    int64_t offset, before; // tick minus picture index; the last picture taken
    bool fixed;
} choice_t;

// The number of the picture for tick n, whose media time is given: the nearest.
// Near the middle between two the choice stays as it was, so jitter does not
// repeat and drop pictures in turn.
static int64_t nearest(choice_t *c, int64_t n, int64_t media) {
    double exact = (double)media * tx.v.rn / ((double)SEC * tx.v.rd), off = (double)(n - c->offset) - exact;
    if (!c->fixed || off > 0.75 || off < -0.75) {
        c->offset = n - (int64_t)(exact + 0.5);
        c->fixed = true;
    }
    return n - c->offset;
}

// That picture. NULL: nothing new, the last one again. The caller holds vid.m.
static frame_t *choose(choice_t *c, int64_t n, int64_t media) {
    int64_t want = nearest(c, n, media);
    frame_t *best = NULL; // the newest that is not younger than wanted, else the oldest there is
    for (int i = 0; i < FRAMES; i++) {
        frame_t *f = &vid.in[i];
        if (f->index < 0 || f->busy) continue;
        if (!best || (f->index <= want ? (best->index > want || f->index > best->index) : (best->index > want && f->index < best->index))) best = f;
    }
    if (!best || want <= c->before || best->index <= c->before) return NULL;
    if (c->before >= 0 && best->index > c->before + 1) atomic_fetch_add(&tx.dropped, best->index - c->before - 1);
    c->before = best->index;
    best->busy = true;
    return best;
}

// Waits until tick n is 'lead' away. After a jump of the clock, or when it is
// long past, n becomes the next one that can still be reached.
static int64_t wait_tick(int64_t n, unsigned *generation, choice_t *c) {
    if (*generation != clock_generation() || tick_time(n) - vid.lead < clock_tai() - SEC / 10) {
        *generation = clock_generation();
        n = tick_after(clock_tai() + vid.lead);
        c->fixed = false;
    }
    sleep_until(tick_time(n) - vid.lead);
    return n;
}

static void *encode_video(void *arg) {
    (void)arg;
    choice_t c = {.before = -1};
    unsigned generation = clock_generation();
    int slot = -1;
    for (int64_t n = tick_after(clock_tai() + vid.lead); !atomic_load(&stopping); n++) {
        n = wait_tick(n, &generation, &c);
        int64_t media;
        if (!atomic_load(&vs.wanted)) { // begins with a new picture, not with the last one before
            c.before = slot = -1;
            continue;
        }
        if (!media_at(tick_time(n), &media)) continue;
        pthread_mutex_lock(&vid.m);
        frame_t *best = choose(&c, n, media);
        if (!best) {
            if (slot >= 0) {
                atomic_fetch_add(&tx.repeated, 1);
                vid.out[slot].last_tick = n;
                vid.tick[n % TICKS] = n;
                vid.tick_out[n % TICKS] = slot;
            }
            pthread_mutex_unlock(&vid.m);
            continue;
        }
        int next = -1;
        for (int i = 0; i < CODED && next < 0; i++)
            if (i != vid.sending && i != slot && (vid.out[i].last_tick < n - 2 || vid.out[i].last_tick > n)) next = i; // later: the clock went back
        pthread_mutex_unlock(&vid.m);
        bool ok = next >= 0 && encode(best->data, vid.out[next].data);
        pthread_mutex_lock(&vid.m);
        best->busy = false;
        best->index = -1;
        if (ok) {
            slot = next;
            vid.out[slot].index = c.before;
            vid.out[slot].last_tick = n;
            vid.tick[n % TICKS] = n;
            vid.tick_out[n % TICKS] = slot;
        }
        pthread_mutex_unlock(&vid.m);
    }
    return NULL;
}

static void *send_video(void *arg) {
    stream_t *s = arg;
    realtime(20);
    for (int i = 0; i < vid.count; i++) rtp_head(vid.packets[i].head, tx.v.pt, s->ssrc);
    unsigned generation = clock_generation();
    int64_t period = tick_time(1);
    // TR-10-1 has no blanking for these senders; the end of the period stays
    // free for a thread that wakes up late.
    int64_t length = period * 92 / 100;
    for (int64_t n = tick_after(clock_tai()); !atomic_load(&stopping); n++) {
        if (generation != clock_generation() || tick_time(n) < clock_tai() - period) {
            int64_t next = tick_after(clock_tai());
            if (generation == clock_generation() && next > n) atomic_fetch_add(&tx.late, next - n); // these get no picture at all
            generation = clock_generation();
            n = next;
        }
        int64_t t = tick_time(n);
        take_over(s);
        sleep_until(t);
        pthread_mutex_lock(&vid.m);
        if (!s->on) vid.sending = -1;
        else if (vid.tick[n % TICKS] == n) vid.sending = vid.tick_out[n % TICKS];
        else if (vid.sending >= 0) atomic_fetch_add(&tx.late, 1); // not ready: the one before again
        int slot = vid.sending;
        pthread_mutex_unlock(&vid.m);
        if (slot < 0) continue;
        uint32_t rtp = (uint32_t)muldiv(n, (int64_t)VIDEO_CLOCK * tx.v.rd, tx.v.rn);
        if (!enc.raw) jxs_timecode(vid.out[slot].data, t, &tx.v);
        send_report(s, t, rtp);
        send_picture(s, vid.packets, vid.count, vid.out[slot].data, rtp, (uint32_t)n, enc.raw, t, length, period);
    }
    return NULL;
}

// ---- H.264 and H.265 ----

// A second FFmpeg encodes. It gets a picture for every tick, also when the
// source has none, so its pictures belong to the ticks one after the other.
// Their sizes differ, and a coded picture cannot be left out or repeated: they
// queue up and go out with at most the announced bit rate.
enum { UNITS = 32, MOST = 8192 };
#define CODED_LEAD (150 * SEC / 1000) // for the encoder, to begin with
#define CODED_LEAD_MOST (500 * SEC / 1000)

typedef struct {
    uint8_t *data;
    size_t len, cap;
    int64_t tick, ready; // when the encoder had it
    bool key;
} unit_t;

static struct {
    pthread_mutex_t m;
    pthread_cond_t change;
    int in, out; // pipes to and from the encoder
    int64_t ticks[2 * UNITS]; // of the pictures inside the encoder
    unsigned given, taken;
    unit_t unit[UNITS];
    atomic_uint filled, sent;
    double heard; // when the encoder gave a picture, or had none to give
    int64_t kbit; // on the wire, with IP, UDP and RTP
} cod = {.m = PTHREAD_MUTEX_INITIALIZER, .change = PTHREAD_COND_INITIALIZER};

static void *feed_encoder(void *arg) {
    (void)arg;
    choice_t c = {.before = -1};
    unsigned generation = clock_generation();
    frame_t *held = NULL;
    for (int64_t n = tick_after(clock_tai() + vid.lead); !atomic_load(&stopping); n++) {
        n = wait_tick(n, &generation, &c);
        int64_t media;
        if (!atomic_load(&vs.wanted)) { // it rests, and may keep a picture back meanwhile: that is no fault
            c.before = -1;
            pthread_mutex_lock(&cod.m);
            cod.heard = now();
            pthread_mutex_unlock(&cod.m);
            continue;
        }
        if (!media_at(tick_time(n), &media)) continue;
        pthread_mutex_lock(&vid.m);
        frame_t *best = choose(&c, n, media);
        if (best && held) {
            held->index = -1;
            held->busy = false;
        }
        if (best) held = best;
        else if (held) atomic_fetch_add(&tx.repeated, 1);
        pthread_mutex_unlock(&vid.m);
        if (!held) continue;
        pthread_mutex_lock(&cod.m);
        bool room = cod.given - cod.taken < 2 * UNITS;
        if (cod.given == cod.taken) cod.heard = now();
        if (room) cod.ticks[cod.given++ % (2 * UNITS)] = n;
        pthread_mutex_unlock(&cod.m);
        if (room && !write_full(cod.in, held->data, input_size(&tx.v))) break;
    }
    return NULL;
}

static void *read_encoder(void *arg) {
    (void)arg;
    for (;;) {
        unit_t *u = &cod.unit[cod.filled % UNITS];
        pthread_mutex_lock(&cod.m);
        while (cod.filled - cod.sent == UNITS) pthread_cond_wait(&cod.change, &cod.m);
        pthread_mutex_unlock(&cod.m);
        if (!(u->len = read_flv(cod.out, &u->data, &u->cap, &u->key))) break;
        u->ready = clock_tai();
        pthread_mutex_lock(&cod.m);
        bool known = cod.taken != cod.given;
        cod.heard = now();
        if (known) {
            u->tick = cod.ticks[cod.taken++ % (2 * UNITS)];
            cod.filled++;
            pthread_cond_broadcast(&cod.change);
        }
        pthread_mutex_unlock(&cod.m);
        if (!known) break; // more pictures than it got
    }
    if (!atomic_load(&stopping)) complain("the encoder ended");
    stop_ffmpeg();
    return NULL;
}

static uint32_t tick_rtp(int64_t n) { return (uint32_t)muldiv(n, (int64_t)VIDEO_CLOCK * tx.v.rd, tx.v.rn); }

static void *send_coded(void *arg) {
    stream_t *s = arg;
    int64_t last = -1, free_at = 0;
    int seen = 0, late = 0;
    bool waiting = true; // for a picture receivers can start with
    realtime(20);
    for (;; cod.sent++) {
        for (bool more = false; !more;) {
            pthread_mutex_lock(&cod.m);
            pthread_cond_broadcast(&cod.change);
            while (cod.filled == cod.sent && !turned(s)) pthread_cond_wait(&cod.change, &cod.m);
            more = cod.filled != cod.sent;
            pthread_mutex_unlock(&cod.m);
            waiting |= take_over(s);
        }
        unit_t *u = &cod.unit[cod.sent % UNITS];
        int64_t t = tick_time(u->tick), ahead = t - clock_tai();
        coded_info info;
        if (!s->on || ahead > SEC || ahead < -SEC) waiting = true;
        else if (waiting && u->key && coded_look(&tx.v, u->data, u->len, &info)) {
            size_t n = video_block(s->block, &tx.v, 0, 0);
            s->block_len = n + coded_block(s->block + n, &tx.v, &info);
            s->block_len += pep_block(s->block + s->block_len, tx.v.pep);
            waiting = false;
            last = u->tick - 1;
            static bool told;
            if (!told) emit("{\"event\":\"started\",\"profile_level_id\":\"%02X%02X%02X\",\"profile_id\":%d,\"tier\":%d,\"level_id\":%d,"
                            "\"compatibility\":\"%08X\",\"constraints\":\"%04X%08X\",\"bitrate_kbit\":%lld}",
                            info.profile_level[0], info.profile_level[1], info.profile_level[2], info.profile, info.tier, info.level,
                            get32(info.compatible), get16(info.constraints), get32(info.constraints + 2), (long long)cod.kbit);
            told = true;
        }
        if (waiting) continue;
        int count = cut_coded(&tx.v, u->data, u->len, vid.packets, MOST);
        if (!count) { waiting = true; continue; }
        // A report for every picture, also for one the encoder had no time for (TR-10-15 parts 2 and 3).
        if (u->tick - last > TICKS) last = u->tick - 1;
        for (int64_t n = last + 1; n < u->tick; n++) send_report(s, tick_time(n), tick_rtp(n));
        last = u->tick;
        sleep_until(t);
        int64_t start = clock_tai(), bytes = 0;
        if (u->ready > t) {
            atomic_fetch_add(&tx.late, 1);
            late++;
        }
        if (++seen == 50) { // a slow encoder gets more time, until its pictures are ready
            if (late > 5 && vid.lead < CODED_LEAD_MOST) atomic_fetch_add(&vid.lead, 40 * SEC / 1000);
            seen = late = 0;
        }
        if (free_at > start && free_at < start + SEC) start = free_at;
        for (int i = 0; i < count; i++) bytes += vid.packets[i].len + vid.packets[i].head_len + 28 + (tx.v.pep ? 10 : 0);
        int64_t length = muldiv(bytes * 8, SEC / 1000, cod.kbit);
        send_report(s, t, tick_rtp(u->tick));
        send_picture(s, vid.packets, count, u->data, tick_rtp(u->tick), 0, false, start, length, length);
        free_at = start + length;
    }
    return NULL;
}

static bool open_coded(char **encoder) {
    // Fragments add about 3 percent; the rest is for small packets and reports.
    cod.kbit = tx.v.kbit * 104LL / 100 + 100;
    vid.lead = CODED_LEAD;
    vid.packets = calloc(MOST, sizeof *vid.packets);
    return vid.packets && start_coder(encoder, &cod.in, &cod.out) > 0;
}

static bool open_video(void) {
    int cpus = (int)sysconf(_SC_NPROCESSORS_ONLN);
    enc.raw = strcmp(tx.v.codec, "raw") == 0;
    for (int i = 0; i < FRAMES; i++) {
        vid.in[i].index = -1;
        if (!(vid.in[i].data = malloc(input_size(&tx.v)))) return false;
    }
    if (tx.coded) return true;
    size_t p = (size_t)tx.v.w * tx.v.h;
    if (enc.raw) {
        bool rgb = strcmp(tx.v.sampling, "RGB") == 0;
        vid.size = rgb ? p * 3 : p / 2 * 5;
        if (posix_memalign((void **)&enc.planes, 64, p * 4)) return false;
        vid.packets = cut_raw(&tx.v, &vid.count);
    } else {
        enc.jxs = jxs_encoder_open(&tx.v, cpus > 8 ? 8 : cpus);
        if (!enc.jxs) return false;
        jxs_encoder_info(enc.jxs, &enc.codestream, &enc.ppih, &enc.plev);
        vid.size = JXS_BOXES + enc.codestream;
        vid.packets = cut_jxs(vid.size, &vid.count);
    }
    if (!vid.packets) return false;
    // A picture and a half to convert and encode.
    vid.lead = tick_time(1) * 3 / 2 + SEC / 500;
    for (int i = 0; i < CODED; i++) {
        vid.out[i].index = vid.out[i].last_tick = -1;
        if (posix_memalign((void **)&vid.out[i].data, 64, vid.size)) return false;
    }
    for (int i = 0; i < TICKS; i++) vid.tick[i] = -1;
    return true;
}

// ---- sound ----

#define RING (2 * AUDIO_CLOCK) // sample frames
static struct {
    int32_t *ring;
    atomic_llong written; // sample frames so far
} snd;

static void *read_audio(void *arg) {
    (void)arg;
    size_t frame = (size_t)tx.a.channels * 4;
    int64_t w = 0;
    size_t part = 0; // bytes of an unfinished sample frame
    for (;;) {
        size_t at = (size_t)(w % RING) * frame + part, room = (size_t)RING * frame - at;
        if (room > 480 * frame) room = 480 * frame;
        ssize_t r = read(tx.audio_fd, (uint8_t *)snd.ring + at, room);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) break;
        part += (size_t)r;
        w += (int64_t)(part / frame);
        part %= frame;
        atomic_store(&snd.written, w);
        if (!tx.has_video || !atomic_load(&vs.wanted)) atomic_store(&tx.last_input, now()); // a picture nobody wants may stand still
        arrived(muldiv(w, SEC, AUDIO_CLOCK), 0);
    }
    if (tx.has_video) return NULL; // the picture may go on alone
    stop_ffmpeg();
    return NULL;
}

// Undecoded sound for AES3 comes besides the decoded one, in bursts with
// their time. As long as there are some, they are sent instead. A clock that
// runs differently only changes how much stuffing lies between them.
enum { BURSTS = 32 };
static struct {
    burst_t *of; // from 'taken' to 'put'
    atomic_uint put, taken;
    int word;       // the next one of the burst on its way out, 0: none is
    int64_t ended;  // the sample after the last one
    bool data, any; // the present block is described as data
    uint8_t status[24];
} bur;

static void burst_in(int64_t at, const burst_t *t) {
    if (bur.put - bur.taken == BURSTS) return; // nobody takes them
    burst_t *q = &bur.of[bur.put % BURSTS];
    memcpy(q->word, t->word, (size_t)t->words * sizeof *q->word);
    q->words = t->words;
    q->at = at;
    bur.put++;
}

static void frame_in(int64_t pts, const uint8_t *b, size_t n) {
    static burst_t t;
    if (burst_ac3(&t, b, n)) burst_in(muldiv(pts, AUDIO_CLOCK, VIDEO_CLOCK), &t);
}

static void *read_bursts(void *arg) {
    static burst_t t;
    static ts_t ts;
    uint8_t packet[188];
    (void)arg;
    if (tx.bursts == FROM_TS)
        while (read_full(tx.burst_fd, packet, sizeof packet) && ts_take(&ts, packet, frame_in)) {}
    else
        while (read_full(tx.burst_fd, &t, offsetof(burst_t, word)) && t.words > 3 && t.words <= BURST_WORDS &&
               read_full(tx.burst_fd, t.word, (size_t)t.words * sizeof *t.word)) burst_in(t.at, &t);
    if (!atomic_load(&stopping)) complain("no more undecoded sound");
    close(tx.burst_fd); // so that nobody waits; the decoded sound goes on
    return NULL;
}

// One sample of both channels as AES3: a burst when there is one, else the
// plain sound x. n: its number on the clock, next: its place in the source.
static void aes3_out(stream_t *s, int64_t n, int64_t next, const uint32_t x[2], uint8_t *o) {
    int at = (int)(n % AES3_BLOCK);
    burst_t *t = NULL;
    for (; bur.taken != bur.put; bur.taken++) {
        t = &bur.of[bur.taken % BURSTS];
        if (bur.word || (t->at + t->words / 2 > next - AUDIO_CLOCK / 50 && t->at < next + 5 * AUDIO_CLOCK)) break;
        t = NULL; // far too late, or its time makes no sense
    }
    if (at == 0) {
        bool data = bur.word || (t && t->at <= next + AES3_BLOCK) || (bur.any && llabs(next - bur.ended) < BURST_APART);
        if (data != bur.data || !bur.status[0]) {
            aes3_status(bur.status, bur.data = data);
            tx.a.bits = data ? 16 : 24;
            describe(s);
            s->changes++;
        }
    }
    uint32_t w[2] = {0, 0};
    if (!bur.data) {
        w[0] = x[0] >> 8;
        w[1] = x[1] >> 8;
    } else if (t && (bur.word || t->at <= next)) {
        for (int k = 0; k < 2 && bur.word < t->words; k++) w[k] = t->word[bur.word++];
        if (bur.word >= t->words) {
            bur.word = 0;
            bur.any = true;
            bur.ended = next + 1;
            bur.taken++;
        }
    }
    put32(o, aes3_word(bur.status, at, false, bur.data, w[0]));
    put32(o + 4, aes3_word(bur.status, at, true, bur.data, w[1]));
}

static void *send_audio(void *arg) {
    stream_t *s = arg;
    realtime(21); // sound before picture: a late packet is heard at once
    int per = (int)((int64_t)AUDIO_CLOCK * tx.a.ptime_us / 1000000), ch = tx.a.channels, bytes = tx.a.aes3 ? 4 : tx.a.bits / 8;
    int reports = 10000 / tx.a.ptime_us;
    uint8_t packet[1500], sealed[1500];
    size_t size = 12 + (size_t)(per * ch * bytes);
    rtp_head(packet, tx.a.pt, s->ssrc);
    unsigned generation = clock_generation();
    int64_t next = 0, sent = 0, since = 0; // since: samples since the last correction
    bool placed = false;
    for (int64_t n = muldiv(clock_tai(), AUDIO_CLOCK, SEC * per) + 1; !atomic_load(&stopping); n++) {
        int64_t t = muldiv(n * per, SEC, AUDIO_CLOCK);
        if (take_over(s)) {
            sent = 0; // a report first
            bur.word = 0; // the rest of a burst is of no use
            bur.data = bur.any = false;
            bur.status[0] = 0; // describe it anew
        }
        if (generation != clock_generation() || t < clock_tai() - SEC / 10) {
            generation = clock_generation();
            n = muldiv(clock_tai(), AUDIO_CLOCK, SEC * per) + 1;
            t = muldiv(n * per, SEC, AUDIO_CLOCK);
            placed = false;
        }
        sleep_until(t);
        int64_t media;
        if (!media_at(t, &media) || !s->on) continue;
        int64_t want = muldiv(media, AUDIO_CLOCK, SEC), w = atomic_load(&snd.written);
        int64_t off = want - next;
        since += per;
        if (!placed || llabs(off) > AUDIO_CLOCK / 100) {
            next = want;
            placed = true;
        } else if (llabs(off) >= 2 && since * llabs(off) >= AUDIO_CLOCK) {
            // Leaves one sample out or sends one twice, spread over the time:
            // many at once are heard as a change of pitch.
            next += off > 0 ? 1 : -1;
            since = 0;
        }
        int from[2];
        sound_map(ch, from);
        uint8_t *o = packet + 12;
        bool gap = false;
        for (int i = 0; i < per; i++, next++) {
            bool there = next >= 0 && next < w && next > w - RING + 960;
            if (!there) gap = true;
            const int32_t *in = snd.ring + (next < 0 ? 0 : next % RING) * ch;
            if (tx.a.aes3) {
                aes3_out(s, n * per + i, next, (uint32_t[2]){there ? (uint32_t)in[0] : 0, there ? (uint32_t)in[1] : 0}, o);
                o += 8;
                continue;
            }
            for (int c = 0; c < ch; c++, o += bytes) {
                int k = tx.a.mapped ? from[c] : c;
                uint32_t x = there && k >= 0 ? (uint32_t)in[k] : 0;
                o[0] = (uint8_t)(x >> 24);
                o[1] = (uint8_t)(x >> 16);
                if (bytes == 3) o[2] = (uint8_t)(x >> 8);
            }
        }
        if (gap) atomic_fetch_add(&tx.silent, 1);
        uint32_t rtp = (uint32_t)(n * per);
        if (sent++ % reports == 0) send_report(s, t, rtp);
        put16(packet + 2, s->seq++);
        put32(packet + 4, rtp);
        size_t n_out = size;
        if (tx.a.pep && !(n_out = pep_seal(tx.a.pep, true, packet, size, NULL, 0, 0, sealed))) { complain("the stream cannot be encrypted"); _exit(1); }
        s->octets += (uint32_t)(size - 12);
        atomic_fetch_add(&s->total, 1);
        send_one(s, (struct iovec){tx.a.pep ? sealed : packet, n_out}, tx.a.ptime_us * 500LL); // its copy half a packet later
    }
    return NULL;
}

// ---- ancillary data ----

// The packets of the source with the time of their picture, from 'taken' to
// 'put'. Each goes out once, with the picture it came with or the next one.
enum { ANCS = 2048, MOST_AT_ONCE = 32 }; // the latter: RTP packets for one picture
static struct {
    anc_t *of;
    atomic_uint put, taken;
} anc;

static void *read_data(void *arg) {
    static anc_t a;
    (void)arg;
    while (read_full(tx.data_fd, &a, sizeof a) && a.len >= 0 && a.len <= ANC_MOST) {
        if (!tx.has_video && !tx.has_audio) arrived(a.at, 0); // nothing else tells the time
        if (!a.len || anc.put - anc.taken == ANCS) continue;
        anc.of[anc.put % ANCS] = a;
        anc.put++;
    }
    if (!atomic_load(&stopping)) complain("no more ancillary data");
    close(tx.data_fd);
    return NULL;
}

// The next packet that belongs to this picture or to one before it. NULL: there is none.
static const anc_t *next_anc(int64_t picture) {
    int64_t t = tick_time(picture);
    for (; anc.taken != anc.put; anc.taken++) {
        const anc_t *a = &anc.of[anc.taken % ANCS];
        if (a->at < t - SEC || a->at > t + 5 * SEC || (tx.d.reshaped && anc_shape(a->b))) continue; // the clock of the source jumped
        int64_t of = (muldiv(2 * a->at, tx.v.rn, SEC * (int64_t)tx.v.rd) + 1) >> 1;
        return of <= picture ? a : NULL;
    }
    return NULL;
}

// A packet for every picture, an empty one when there is no data (ST 2110-40 section 5.5).
static void *send_data(void *arg) {
    stream_t *s = arg;
    realtime(20);
    uint8_t packet[1500], sealed[1500], *out = packet + 12 + ANC_HEAD;
    size_t room = 1460 - 8 - 12 - ANC_HEAD - (tx.d.pep ? PEP_HEADER : 0) - (s->fec ? FEC_HEADER : 0);
    choice_t c = {0};
    unsigned generation = clock_generation();
    for (int64_t n = tick_after(clock_tai()); !atomic_load(&stopping); n++) {
        if (generation != clock_generation() || tick_time(n) < clock_tai() - tick_time(1)) {
            generation = clock_generation();
            n = tick_after(clock_tai());
            c.fixed = false;
        }
        int64_t t = tick_time(n), media;
        take_over(s);
        sleep_until(t);
        if (!s->on) {
            anc.taken = anc.put; // it would be old when the stream comes back
            continue;
        }
        bool on = media_at(t, &media);
        int64_t picture = on ? nearest(&c, n, media) : 0;
        send_report(s, t, tick_rtp(n));
        bool more = true;
        for (int k = 1; more; k++) {
            size_t len = 0, size;
            int count = 0;
            for (const anc_t *a; on && count < 255 && (a = next_anc(picture)) && len + (size_t)a->len <= room; count++) {
                memcpy(out + len, a->b, (size_t)a->len);
                len += (size_t)a->len;
                anc.taken++;
            }
            more = on && k < MOST_AT_ONCE && next_anc(picture);
            rtp_head(packet, tx.d.pt | (more ? 0 : 0x80), s->ssrc);
            put16(packet + 2, s->seq);
            put32(packet + 4, tick_rtp(n));
            anc_head(packet + 12, s->high, count, len);
            if (!++s->seq) s->high = (s->high + 1) & 0xffff;
            size = 12 + ANC_HEAD + len;
            s->octets += (uint32_t)(ANC_HEAD + len);
            if (tx.d.pep && !(size = pep_seal(tx.d.pep, true, packet, size, NULL, 0, ANC_HEAD, sealed))) { complain("the stream cannot be encrypted"); _exit(1); }
            atomic_fetch_add(&s->total, 1);
            send_one(s, (struct iovec){tx.d.pep ? sealed : packet, size}, 0);
        }
    }
    return NULL;
}

// ---- running ----

// Waits for the server to switch or move a stream.
static void *follow_places(void *arg) {
    static target_t was[KINDS], is[KINDS];
    memcpy(was, tx.net.place, sizeof was);
    stream_t *const of[KINDS] = {&vs, &as, &ds};
    const bool has[KINDS] = {tx.has_video, tx.has_audio, tx.has_data};
    struct stat known = {0};
    for (int missed = 0;; usleep(LOOK_US)) {
        if (!file_changed(tx.net.places, &known) || !read_places(tx.net.places, is)) continue;
        bool all = true;
        for (int k = 0; k < KINDS; k++) {
            if (!has[k] || !is[k].given || !memcmp(&is[k], &was[k], sizeof is[k])) continue;
            if (turn(of[k], &is[k])) was[k] = is[k];
            else all = false;
        }
        if (all) missed = 0;
        else if (++missed > SEC / 1000 / LOOK_US) { complain("the key file of a stream is missing"); _exit(1); }
        else memset(&known, 0, sizeof known); // look again
        pthread_mutex_lock(&cod.m); // it may be waiting for a picture
        pthread_cond_broadcast(&cod.change);
        pthread_mutex_unlock(&cod.m);
    }
    return arg;
}

static bool stalled;

static void tell_paths(stream_t *s) {
    if (s->ways < 2) return;
    bool works[2];
    for (int k = 0; k < 2; k++) { // a path that drops packets is no protection, even when some get through
        way_t *w = &s->way[k];
        long long errors = atomic_load(&w->errors);
        works[k] = atomic_load(&w->works) && errors <= w->told;
        w->told = errors;
    }
    emit("{\"event\":\"sent_paths\",\"kind\":\"%s\",\"path_errors\":[%lld,%lld],\"works\":[%s,%s],\"protected\":%s}", kinds[s->kind],
         atomic_load(&s->way[0].errors), atomic_load(&s->way[1].errors), works[0] ? "true" : "false", works[1] ? "true" : "false",
         works[0] && works[1] ? "true" : "false");
}

static long long errors_of(const stream_t *s) { return atomic_load(&s->way[0].errors) + atomic_load(&s->way[1].errors); }

// How each stream is doing, for NMOS (nmos_monitor.go).
static void tell_health(const stream_t *s, long long late) {
    emit("{\"event\":\"sent_health\",\"kind\":\"%s\",\"packets\":%lld,\"late\":%lld,\"path_errors\":[%lld,%lld],\"works\":[%s,%s]}", kinds[s->kind], atomic_load(&s->total), late,
         atomic_load(&s->way[0].errors), atomic_load(&s->way[1].errors),
         atomic_load(&s->way[0].works) ? "true" : "false", atomic_load(&s->way[1].works) ? "true" : "false");
}

static void watch(void) {
    static double told, health;
    double t = now();
    if ((tx.has_video || tx.has_audio) && t - atomic_load(&tx.last_input) > STALL) {
        complain("no new %s for %d seconds", tx.has_video ? "picture" : "sound", STALL);
        stalled = true;
        stop_ffmpeg();
        return;
    }
    if (tx.coded) {
        pthread_mutex_lock(&cod.m);
        bool hangs = cod.given != cod.taken && t - cod.heard > STALL;
        pthread_mutex_unlock(&cod.m);
        if (hangs) {
            complain("the encoder gave no picture for %d seconds", STALL);
            stalled = true;
            stop_ffmpeg();
            return;
        }
    }
    if (t - health >= 1) {
        health = t;
        if (tx.has_video) tell_health(&vs, atomic_load(&tx.late));
        if (tx.has_audio) tell_health(&as, 0);
        if (tx.has_data) tell_health(&ds, 0);
    }
    if (t - told < 5) return;
    told = t;
    emit("{\"event\":\"stats\",\"frames\":%lld,\"repeated\":%lld,\"dropped\":%lld,\"late\":%lld,"
         "\"video_packets\":%lld,\"audio_packets\":%lld,\"silent\":%lld,\"errors\":%lld}",
         atomic_load(&tx.frames), atomic_load(&tx.repeated), atomic_load(&tx.dropped), atomic_load(&tx.late),
         atomic_load(&vs.total), atomic_load(&as.total), atomic_load(&tx.silent), errors_of(&vs) + errors_of(&as) + errors_of(&ds));
    tell_paths(&vs);
    tell_paths(&as);
    tell_paths(&ds);
}

// The blocks that describe a stream in its reports. For H.264 and H.265
// send_coded does it, because they depend on the picture.
static void describe(stream_t *s) {
    if (s->kind == VIDEO && tx.coded) return;
    // Nothing about ancillary data itself (TR-10-4 section 10).
    size_t n = s->kind == VIDEO ? video_block(s->block, &tx.v, enc.ppih, enc.plev) : s->kind == AUDIO ? audio_block(s->block, &tx.a) : 0;
    s->block_len = n + pep_block(s->block + n, *pep_of(s));
}

int run_send(const net_t *n, video_t *v, audio_t *a, data_t *d, bursts_t bursts, char **ffmpeg, char **encoder) {
    uint32_t r[3];
    bool any = false; // a stream has a path that works
    tx.net = *n;
    if ((tx.has_video = v != NULL)) tx.v = *v;
    tx.coded = v && is_coded(v);
    if (v) { // what else goes into a packet
        size_t more = (v->pep ? PEP_HEADER : 0) + (v->fec ? FEC_HEADER : 0);
        packet_room = (packet_room - more) / 8 * 8;
        raw_room -= more;
        coded_room -= more;
    }
    if ((tx.has_audio = a != NULL)) tx.a = *a;
    if ((tx.has_data = d != NULL)) {
        tx.d = *d;
        tx.v.rn = d->rn; // also without a picture
        tx.v.rd = d->rd;
    }
    // One name for both streams of a source; random, so it tells nothing (RFC 7022).
    if (getrandom(r, sizeof r, 0) != sizeof r) return 1;
    snprintf(tx.cname, sizeof tx.cname, "%08x%08x%08x", r[0], r[1], r[2]);

    if (v) {
        if (!open_video()) return 1;
        vs.each = v->fec && (tx.coded || (int64_t)vid.count * v->rn / v->rd < FEC_FAST);
        if (v->fec && !(vs.fec = fec_tx_open(vs.each))) return 1;
        any = open_stream(&vs, v->path, v->paths, n->dscp_video);
        if (!any && !n->two && n->place[VIDEO].on) return 1;
        if (tx.coded && !open_coded(encoder)) return 1;
    }
    if (v && !tx.coded) {
        describe(&vs);
        // Bit rate on the wire with IP, UDP and RTP, as the SDP wants it (ST 2110-22 section 7.3).
        int64_t bytes = 0;
        for (int i = 0; i < vid.count; i++) bytes += vid.packets[i].len + vid.packets[i].head_len + 28 + (v->pep ? i ? 8 : 20 : 0);
        emit("{\"event\":\"started\",\"ppih\":\"%04x\",\"plev\":\"%04x\",\"bitrate_kbit\":%lld,\"packets\":%d}", enc.ppih, enc.plev,
             (long long)(muldiv(bytes * 8, v->rn, (int64_t)v->rd * 1000) + 1), vid.count);
    }
    if (a) {
        if ((tx.bursts = bursts) && !(bur.of = calloc(BURSTS, sizeof *bur.of))) return 1;
        if (!(snd.ring = calloc(RING, (size_t)a->channels * 4)) || (a->fec && !(as.fec = fec_tx_open(true)))) return 1;
        bool ok = open_stream(&as, a->path, a->paths, n->dscp_audio);
        if (!ok && !n->two && n->place[AUDIO].on) return 1;
        any |= ok;
        describe(&as);
    }
    if (d) {
        if (!(anc.of = calloc(ANCS, sizeof *anc.of)) || (d->fec && !(ds.fec = fec_tx_open(true)))) return 1;
        bool ok = open_stream(&ds, d->path, d->paths, n->dscp_video);
        if (!ok && !n->two && n->place[DATA].on) return 1;
        any |= ok;
        describe(&ds);
    }
    if (!any) { complain("neither of the two network ports can send"); return 1; }
    signal(SIGPIPE, SIG_IGN); // a write to an encoder that ended then just fails
    int theirs[4] = {3, 4}, fds[4], count = 2;
    if (bursts) theirs[count++] = BURST_FD;
    if (d && d->given) theirs[count++] = DATA_FD;
    if (!start_ffmpeg(ffmpeg, false, theirs, fds, count)) return 1;
    tx.video_fd = fds[0];
    tx.audio_fd = fds[1];
    tx.burst_fd = fds[2];
    tx.data_fd = fds[count - 1];
    atomic_store(&tx.last_input, now());
    pthread_t t[10];
    int k = 0, bad = 0;
    if (v) {
        bad |= pthread_create(&t[k++], NULL, read_video, NULL);
        bad |= pthread_create(&t[k++], NULL, tx.coded ? feed_encoder : encode_video, NULL);
        bad |= pthread_create(&t[k++], NULL, tx.coded ? send_coded : send_video, &vs);
        if (tx.coded) bad |= pthread_create(&t[k++], NULL, read_encoder, NULL);
    }
    if (a) {
        bad |= pthread_create(&t[k++], NULL, read_audio, NULL);
        if (bursts) bad |= pthread_create(&t[k++], NULL, read_bursts, NULL);
        bad |= pthread_create(&t[k++], NULL, send_audio, &as);
    }
    if (d) {
        if (d->given) bad |= pthread_create(&t[k++], NULL, read_data, NULL);
        bad |= pthread_create(&t[k++], NULL, send_data, &ds);
    }
    if (n->places) bad |= pthread_create(&t[k++], NULL, follow_places, NULL);
    if (bad) { complain("cannot start a thread"); return 1; }
    int code = wait_ffmpeg(watch);
    if (stalled) code = 3;
    else if (code) complain("FFmpeg ended with code %d", code);
    // The threads use memory that ends with the program.
    fflush(NULL);
    _exit(code);
}
