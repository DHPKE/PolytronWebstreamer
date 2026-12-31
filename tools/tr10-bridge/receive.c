// Receiving: RTP streams of TR-10 or ST 2110 senders become pictures and
// sound on two pipes to FFmpeg. Everything that arrives from the network is
// checked: lengths, positions and sizes are never taken on trust.
#define _GNU_SOURCE
#include "bridge.h"
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <unistd.h>

enum { SLOTS = 256, SLOT = 1600, PICTURES = 4, UNITS = 32, SOUNDS = 512, QUIET = 5 };

typedef struct {
    uint8_t b[SLOT];
    int len; // 0: empty
} slot_t;

typedef struct stream stream_t;
struct stream {
    bool video;
    int fd, report_fd, pt, clock, patience;
    pthread_mutex_t m; // guards the time mapping
    bool mapped;
    uint32_t map_rtp, ssrc;
    int64_t map_tai;
    // Order: the next packet wanted and the ones that came before it.
    slot_t *slots;
    bool started;
    uint16_t next;
    int ahead; // packets waiting
    int strange; // packets in a row far outside the window
    uint32_t from; // the sender of the packets
    bool anew;     // what comes now is the first of another sender
    pep_t *pep; // NULL: not encrypted
    const char *codec;
    void (*take)(const uint8_t *payload, int len, uint32_t rtp, bool marker);
    void (*lost)(void);
    _Atomic double last; // when a packet came, 0: none did
    // Two paths or error correction, see receive_merged.
    path_t path[2];
    int paths;
    merge_t *merge;
    bool fec;
    fec_rx_t *fix[2]; // of each path
    int fds[2][3];    // packets, reports and error correction of each path
    struct { bool known; uint32_t ssrc, rtp; int64_t tai; const char *how; } coming; // the report of a sender whose packets are not here yet
    bool own; // reports with the number of the packets' sender have come, so others are of somebody else
    atomic_llong received, lost_packets, repaired, late; // packets; late: they came when their turn was over
};

typedef struct {
    uint8_t *data;
    size_t len;
    uint32_t rtp;
    bool start; // H.264 and H.265: a decoder can begin here
    int field; // 0 progressive, 2 first, 3 second field
    int state; // 0 free, 1 being filled, 2 ready, 3 being decoded
    uint64_t order;
} picture_t;

typedef struct {
    uint8_t data[SLOT];
    int len;
    uint32_t rtp;
} sound_t;

static struct {
    video_t v;
    audio_t a;
    bool has_video, has_audio, has_data, raw, rgb, coded; // coded: H.264 or H.265
    int outs; // channels of the sound FFmpeg gets
    stream_t vs, as, ds;
    atomic_llong broken, skipped, frames, samples, good; // good: pictures that could be used
    atomic_llong min_offset, max_offset;
    int vfd, afd;
    // pictures from the network to the decoder
    pthread_mutex_t m;
    pthread_cond_t ready;
    picture_t pic[UNITS], *cur;
    int pictures; // how many of them are used
    size_t cap;
    joined_t join;
    const uint8_t *params; // parameter sets from the description
    size_t params_len;
    uint64_t order;
    bool cur_bad;
    size_t cur_bytes;
    // sound packets from the network to the writer
    sound_t *sound;
    int sound_in, sound_out;
    pthread_cond_t sound_ready;
    // the time of picture 0 (sound 0 without a picture), and of the newest that arrived
    atomic_llong origin, newest;
    atomic_bool placed;
    // Dolby inside of AES3
    char **decoder;
    bool pass, pass_data;
    _Atomic double data_shut; // until then ancillary data is protected
} rx = {.m = PTHREAD_MUTEX_INITIALIZER,
        .min_offset = INT64_MAX, .max_offset = INT64_MIN};

// ---- time ----

// The clock value of an RTP timestamp: from the last sender report, or, for
// senders without reports, the value nearest to now (mediaclk:direct=0).
static int64_t time_of(stream_t *s, uint32_t rtp) {
    pthread_mutex_lock(&s->m);
    bool mapped = s->mapped;
    int32_t since = (int32_t)(rtp - s->map_rtp);
    int64_t t = s->map_tai + muldiv(since, SEC, s->clock);
    if (since > 1 << 29) { // no more reports for hours: go along, before the difference turns negative
        s->map_tai = t;
        s->map_rtp = rtp;
    }
    pthread_mutex_unlock(&s->m);
    if (mapped) return t;
    int64_t local = muldiv(clock_tai(), s->clock, SEC);
    return muldiv(local + (int32_t)(rtp - (uint32_t)local), SEC, s->clock);
}

static void map_time(stream_t *s, uint32_t ssrc, int64_t tai, uint32_t rtp) {
    pthread_mutex_lock(&s->m);
    s->map_tai = tai;
    s->map_rtp = rtp;
    s->ssrc = ssrc;
    s->mapped = true;
    pthread_mutex_unlock(&s->m);
}

static void check_protection(const stream_t *s, const char *how) {
    if (!how) return;
    if (s == &rx.ds) { // picture and sound go on, and this does too once no report says so any more
        if (atomic_exchange(&rx.data_shut, now() + 10) < now()) complain("the ancillary data is protected with %s, which this server cannot receive", how);
        return;
    }
    complain("this stream is protected with %s, which this server cannot receive", how);
    _exit(1); // nothing of it may reach the decoder
}

// Whether a report belongs to the packets that come. Another device may send
// to the same group. A sender whose reports never carry the number of its
// packets is believed all the same.
static bool own_report(stream_t *s, uint32_t ssrc) {
    pthread_mutex_lock(&s->m);
    bool same = ssrc == s->from;
    if (same) s->own = true;
    bool ok = same || !s->own;
    pthread_mutex_unlock(&s->m);
    return ok;
}

static void keep_report(stream_t *s, uint32_t ssrc, int64_t tai, uint32_t rtp, const char *how) {
    pthread_mutex_lock(&s->m);
    s->coming.known = true;
    s->coming.ssrc = ssrc;
    s->coming.tai = tai;
    s->coming.rtp = rtp;
    s->coming.how = how;
    pthread_mutex_unlock(&s->m);
}

// The packets come from another sender now: the times of the one before are
// worth nothing, but its first report may have come before its packets.
static void new_sender(stream_t *s, uint32_t ssrc) {
    const char *how = NULL;
    pthread_mutex_lock(&s->m);
    s->from = ssrc;
    if (s->ssrc != ssrc) s->mapped = s->own = false;
    if (s->coming.known && s->coming.ssrc == ssrc) {
        s->map_tai = s->coming.tai;
        s->map_rtp = s->coming.rtp;
        s->ssrc = ssrc;
        s->mapped = s->own = true;
        how = s->coming.how;
    }
    s->coming.known = false;
    pthread_mutex_unlock(&s->m);
    check_protection(s, how);
}

static void *receive_reports(void *arg) {
    stream_t *s = arg;
    uint8_t b[SLOT];
    for (;;) {
        ssize_t n = recv(s->report_fd, b, sizeof b, 0);
        if (n < 0 && errno != EINTR) usleep(100000);
        uint32_t ssrc, rtp;
        int64_t tai;
        if (n <= 0 || !parse_report(b, (size_t)n, &ssrc, &tai, &rtp)) continue;
        const char *how = protection(b, (size_t)n, s->pep != NULL);
        if (!own_report(s, ssrc)) { // of another device, or of one whose packets follow
            keep_report(s, ssrc, tai, rtp, how);
            continue;
        }
        check_protection(s, how);
        map_time(s, ssrc, tai, rtp);
    }
    return NULL;
}

// ---- order ----

static void give(stream_t *s, uint8_t *b, int len) {
    int at = 12 + 4 * (b[0] & 15), end = len, ext = 0;
    if (b[0] & 0x10 && at + 4 <= end) {
        ext = at;
        at += 4 + 4 * (int)get16(b + at + 2);
    }
    if (b[0] & 0x20 && end > 0) end -= b[end - 1];
    if (s->pep && at <= end && !pep_unseal(s->pep, b, ext, b + at, (size_t)(end - at), pep_clear(s->codec, b + at, (size_t)(end - at)))) {
        atomic_fetch_add(&s->lost_packets, 1);
        s->lost();
        s->anew = false;
        end = -1; // never as it came
    }
    if (at <= end) s->take(b + at, end - at, get32(b + 4), b[1] & 0x80);
}

static void start_again(stream_t *s) {
    for (int i = 0; i < SLOTS; i++) s->slots[i].len = 0;
    s->ahead = 0;
    pep_gap(s->pep);
    s->lost();
}

// Packets may overtake each other on the way. They wait in a ring until
// their turn; a missing one is given up when too many are waiting behind it.
// quiet: nothing came for a while, so another sender takes over at once.
static void sort_in(stream_t *s, const uint8_t *b, int len, bool quiet) {
    if (len < 12 || len > SLOT || b[0] >> 6 != 2 || (b[1] & 0x7f) != s->pt) return;
    uint16_t seq = (uint16_t)get16(b + 2);
    uint32_t from = get32(b + 8);
    if (!s->started || (quiet && from != s->from)) {
        if (s->started) start_again(s);
        s->started = s->anew = true;
        new_sender(s, from);
        s->next = seq;
    }
    int d = (int16_t)(seq - s->next);
    if (d < 0 || d >= SLOTS) {
        if (++s->strange < 20 && d < 0) { // a late or doubled packet
            atomic_fetch_add(&s->late, 1);
            return;
        }
        if (d >= SLOTS || s->strange >= 20) {   // a long gap, or the sender started again
            start_again(s);
            if (d >= SLOTS && from == s->from) atomic_fetch_add(&s->lost_packets, d);
            if (from != s->from) new_sender(s, from);
            s->next = seq;
        }
    }
    s->strange = 0;
    slot_t *q = &s->slots[seq % SLOTS];
    if (q->len) return;
    memcpy(q->b, b, (size_t)len);
    q->len = len;
    s->ahead++;
    atomic_fetch_add(&s->received, 1);
    for (;;) {
        q = &s->slots[s->next % SLOTS];
        if (q->len) {
            give(s, q->b, q->len);
            q->len = 0;
            s->ahead--;
        } else if (s->ahead > s->patience) {
            atomic_fetch_add(&s->lost_packets, 1);
            s->lost();
        } else break;
        s->next++;
    }
}

static void *receive_packets(void *arg) {
    enum { BATCH = 32 };
    stream_t *s = arg;
    static _Thread_local uint8_t data[BATCH][SLOT];
    struct mmsghdr m[BATCH];
    struct iovec io[BATCH];
    realtime(s->video ? 18 : 19);
    memset(m, 0, sizeof m);
    for (int i = 0; i < BATCH; i++) {
        io[i] = (struct iovec){data[i], SLOT};
        m[i].msg_hdr.msg_iov = &io[i];
        m[i].msg_hdr.msg_iovlen = 1;
    }
    for (;;) {
        int n = recvmmsg(s->fd, m, BATCH, MSG_WAITFORONE, NULL);
        if (n <= 0) {
            if (errno != EINTR) usleep(100000);
            continue;
        }
        double t = now();
        bool quiet = t - atomic_exchange(&s->last, t) >= (double)RESTART / SEC;
        for (int i = 0; i < n; i++)
            if (!(m[i].msg_hdr.msg_flags & MSG_TRUNC)) sort_in(s, data[i], (int)m[i].msg_len, quiet && i == 0);
    }
    return NULL;
}

// ---- two paths, error correction ----

static void merged(void *ctx, uint8_t *packet, int len) {
    stream_t *s = ctx;
    atomic_fetch_add(&s->received, 1);
    s->from = get32(packet + 8);
    give(s, packet, len);
}

static void merge_lost(void *ctx, int count) {
    stream_t *s = ctx;
    atomic_fetch_add(&s->lost_packets, count);
    if (count >= SLOTS) pep_gap(s->pep);
    s->lost();
}

static void merge_restart(void *ctx, uint32_t ssrc) {
    stream_t *s = ctx;
    pep_gap(s->pep);
    s->lost();
    s->anew = ssrc != s->from;
    new_sender(s, ssrc);
}

static void merge_report(stream_t *s, const uint8_t *b, size_t n) {
    uint32_t ssrc, rtp, follows;
    int64_t tai;
    if (!parse_report(b, n, &ssrc, &tai, &rtp)) return;
    const char *how = protection(b, n, s->pep != NULL);
    if (merge_stream(s->merge, &follows) && ssrc != follows) { // a sender that starts, or the last words of one that ended
        keep_report(s, ssrc, tai, rtp, how);
        return;
    }
    check_protection(s, how);
    int32_t newer = (int32_t)(rtp - s->map_rtp);
    if (s->mapped && s->ssrc == ssrc && newer <= 0 && newer > -s->clock / 10) return; // the copy, or one that was overtaken
    map_time(s, ssrc, tai, rtp);
}

static void close_path(stream_t *s, int p) {
    for (int k = 0; k < 3; k++) {
        if (s->fds[p][k] >= 0) close(s->fds[p][k]);
        s->fds[p][k] = -1;
    }
}

static bool open_path(stream_t *s, int p) {
    close_path(s, p);
    for (int k = 0; k < 2; k++) s->fds[p][k] = open_receiver(&s->path[p], k, true);
    if (s->fds[p][0] >= 0 && s->fds[p][1] >= 0) {
        if (s->fec) s->fds[p][2] = open_receiver(&s->path[p], 2, true); // it helps, but the stream does not need it
        return true;
    }
    int why = errno;
    close_path(s, p);
    errno = why;
    return false;
}

typedef struct {
    stream_t *s;
    int path;
    int64_t at;
} arrival_t;

static void repaired(void *ctx, const uint8_t *packet, int len) {
    const arrival_t *a = ctx;
    merge_in(a->s->merge, a->path, packet, len, a->at);
}

// One thread reads both paths, because putting them together needs an order.
// With error correction it reads a single one too, because repairing takes
// time and gaps have to wait for it.
// A path that cannot be opened, or on which nothing comes, is opened again
// from time to time: its network port may have come back as another one.
static void *receive_merged(void *arg) {
    enum { BATCH = 32 };
    stream_t *s = arg;
    static _Thread_local uint8_t data[BATCH][SLOT];
    struct mmsghdr m[BATCH];
    struct iovec io[BATCH];
    int64_t tried[2] = {mono(), mono()};
    merge_stats_t *stats = merge_stats(s->merge);
    realtime(s->video ? 18 : 19);
    memset(m, 0, sizeof m);
    for (int i = 0; i < BATCH; i++) {
        io[i] = (struct iovec){data[i], SLOT};
        m[i].msg_hdr.msg_iov = &io[i];
        m[i].msg_hdr.msg_iovlen = 1;
    }
    for (;;) {
        struct pollfd p[6];
        for (int i = 0; i < 6; i++) p[i] = (struct pollfd){.fd = s->fds[i / 3][i % 3], .events = POLLIN};
        poll(p, 6, merge_waits(s->merge) ? 2 : 200);
        for (int i = 1; i < 6; i += 3) { // reports first: they belong to the packets behind them
            if (!(p[i].revents & POLLIN)) continue;
            ssize_t n = recv(p[i].fd, data[0], SLOT, MSG_DONTWAIT);
            if (n > 0) merge_report(s, data[0], (size_t)n);
        }
        // Then the error correction: the packets sent before it are in their socket by now.
        for (int k = 0; k < 2; k++) {
            ssize_t n;
            for (int turn = 0; turn < 32 && s->fds[k][2] >= 0 && (n = recv(s->fds[k][2], data[0], SLOT, MSG_DONTWAIT | MSG_TRUNC)) >= 0; turn++)
                if (n <= SLOT) fec_rx_parity(s->fix[k], data[0], (int)n, mono());
        }
        bool more = true;
        for (int turn = 0; more && turn < 64; turn++) { // not for ever: reports wait too
            more = false;
            for (int k = 0; k < 2; k++) {
                if (s->fds[k][0] < 0) continue;
                int n = recvmmsg(s->fds[k][0], m, BATCH, MSG_DONTWAIT, NULL);
                if (n <= 0) continue;
                more |= n == BATCH;
                atomic_store(&s->last, now());
                int64_t t = mono();
                for (int i = 0; i < n; i++) {
                    if (m[i].msg_hdr.msg_flags & MSG_TRUNC) continue;
                    int len = (int)m[i].msg_len;
                    uint32_t follows;
                    merge_in(s->merge, k, data[i], len, t);
                    if (s->fec && len >= 12 && merge_stream(s->merge, &follows) && get32(data[i] + 8) == follows) fec_rx_packet(s->fix[k], data[i], len);
                }
            }
        }
        int64_t t = mono();
        for (int k = 0; s->fec && !more && k < s->paths; k++)
            atomic_fetch_add(&s->repaired, fec_rx_repair(s->fix[k], t, repaired, &(arrival_t){s, k, t}));
        merge_tick(s->merge, t);
        for (int k = 0; k < s->paths; k++) {
            bool open = s->fds[k][0] >= 0;
            if (open && s->fec && s->fds[k][2] < 0 && t - tried[k] >= SEC) {
                tried[k] = t;
                s->fds[k][2] = open_receiver(&s->path[k], 2, true);
            }
            if (t - tried[k] < (open ? 10 : 1) * SEC || (open && t - atomic_load(&stats->heard[k]) < 10 * SEC)) continue;
            tried[k] = t;
            open_path(s, k);
        }
    }
    return NULL;
}

static bool open_merged(stream_t *s, const path_t *path, int paths, int slots) {
    pthread_t t;
    memcpy(s->path, path, sizeof s->path);
    s->paths = paths;
    int pt[2] = {path[0].pt, path[1].pt};
    s->merge = merge_open(slots, pt, (merge_out_t){s, merged, merge_lost, merge_restart});
    if (!s->merge) return false;
    memset(s->fds, -1, sizeof s->fds);
    bool any = false;
    for (int k = 0; k < paths; k++) {
        if (s->fec && !(s->fix[k] = fec_rx_open(slots, pt[k]))) return false;
        any |= open_path(s, k);
    }
    if (!any) {
        complain(paths == 2 ? "neither of the two network ports can receive: %s" : "cannot receive: %s", strerror(errno));
        return false;
    }
    return !pthread_create(&t, NULL, receive_merged, s);
}

// Room for about 30 ms, from the highest rate a format can have.
static int video_slots(const video_t *v) {
    double bytes = is_coded(v) ? 0 : strcmp(v->codec, "raw") ? 1.5 : 3;
    double packets = (double)v->w * v->h * v->rn / v->rd * bytes / 1200 * 0.03;
    int slots = 2048;
    while (slots < packets && slots < 16384) slots *= 2;
    return slots;
}

static void tell_paths(const char *kind, stream_t *s) {
    if (s->paths < 2) return;
    merge_stats_t *q = merge_stats(s->merge);
    long long quiet[2], pairs = atomic_exchange(&q->pairs, 0), apart = atomic_exchange(&q->apart, 0), foreign = atomic_exchange(&q->foreign, 0),
              late = atomic_exchange(&q->late, 0);
    for (int k = 0; k < 2; k++) {
        int64_t at = atomic_load(&q->heard[k]);
        quiet[k] = at ? (mono() - at) / 1000000 : -1; // -1: nothing came yet
    }
    // Copies that come later than a gap waits are no help. A few always do when the machine is busy.
    bool safe = quiet[0] >= 0 && quiet[1] >= 0 && quiet[0] < 1000 && quiet[1] < 1000 && pairs > 0 && late * 50 < pairs;
    emit("{\"event\":\"received_paths\",\"kind\":\"%s\",\"path_received\":[%lld,%lld],\"path_lost\":[%lld,%lld],\"quiet_ms\":[%lld,%lld],"
         "\"apart_us\":%lld,\"late\":%lld,\"foreign\":%lld,\"protected\":%s}",
         kind, atomic_load(&q->received[0]), atomic_load(&q->received[1]), atomic_load(&q->lost[0]), atomic_load(&q->lost[1]),
         quiet[0], quiet[1], pairs ? apart / pairs / 1000 : 0, late, foreign, safe ? "true" : "false");
}

// Every second from the start on, also while waiting for the first picture:
// NMOS tells controllers how each stream is doing (nmos_monitor.go).
static void tell_health(const char *kind, stream_t *s) {
    long long came[2] = {atomic_load(&s->received), 0}, lost[2] = {atomic_load(&s->lost_packets), 0}, late = atomic_load(&s->late);
    if (s->merge) {
        merge_stats_t *q = merge_stats(s->merge);
        for (int k = 0; k < 2; k++) {
            came[k] = atomic_load(&q->received[k]);
            lost[k] = atomic_load(&q->lost[k]);
        }
        late = atomic_load(&q->missed);
    }
    emit("{\"event\":\"received_health\",\"kind\":\"%s\",\"packets\":%lld,\"lost\":%lld,\"repaired\":%lld,\"late\":%lld,\"good\":%lld,\"broken\":%lld,"
         "\"path_packets\":[%lld,%lld],\"path_lost\":[%lld,%lld]}",
         kind, atomic_load(&s->received), atomic_load(&s->lost_packets), atomic_load(&s->repaired), late,
         s->video ? atomic_load(&rx.good) : 0, s->video ? atomic_load(&rx.broken) : 0, came[0], came[1], lost[0], lost[1]);
}

static void *report_health(void *arg) {
    (void)arg;
    for (;;) {
        sleep(1);
        if (rx.has_video) tell_health("video", &rx.vs);
        if (rx.has_audio) tell_health("audio", &rx.as);
        if (rx.has_data) tell_health("data", &rx.ds);
    }
    return NULL;
}

static void offset_seen(stream_t *s, uint32_t rtp) {
    int64_t o = clock_tai() - time_of(s, rtp);
    if (o < atomic_load(&rx.min_offset)) atomic_store(&rx.min_offset, o);
    if (o > atomic_load(&rx.max_offset)) atomic_store(&rx.max_offset, o);
}

// ---- pictures from packets ----

static void video_lost(void) { rx.cur_bad = true; }

static picture_t *begin_picture(uint32_t rtp, int field) {
    picture_t *p = NULL;
    pthread_mutex_lock(&rx.m);
    for (int i = 0; i < rx.pictures && !p; i++)
        if (rx.pic[i].state == 0) p = &rx.pic[i];
    if (p) p->state = 1;
    pthread_mutex_unlock(&rx.m);
    rx.cur = p;
    rx.cur_bytes = 0;
    rx.cur_bad = p == NULL; // the decoder cannot follow: this one is left out
    if (!p) atomic_fetch_add(&rx.skipped, 1);
    else {
        p->rtp = rtp;
        p->len = 0;
        p->field = field;
        offset_seen(&rx.vs, rtp);
    }
    atomic_store(&rx.newest, time_of(&rx.vs, rtp)); // also of one left out: FFmpeg may be waiting for the first sound
    return p;
}

static void end_picture(bool complete) {
    picture_t *p = rx.cur;
    if (!p) return;
    if (!complete) atomic_fetch_add(&rx.broken, 1);
    pthread_mutex_lock(&rx.m);
    p->state = complete ? 2 : 0;
    p->order = ++rx.order;
    if (complete) pthread_cond_signal(&rx.ready);
    pthread_mutex_unlock(&rx.m);
    rx.cur = NULL;
}

static bool video_open; // a picture has begun, also one that is left out
static uint32_t video_rtp;

static void take_jxs(const uint8_t *b, int len, uint32_t rtp, bool marker) {
    if (len < 4) return;
    uint32_t h = get32(b);
    if (h >> 30 & 1) { rx.cur_bad = true; return; } // slice packetization is not part of TR-10
    int field = (int)(h >> 27 & 3), counter = (int)((h >> 11 & 0x7ff) * 2048 + (h & 0x7ff));
    if (counter == 0) {
        if (video_open) end_picture(false); // its end was lost
        begin_picture(rtp, field);
        video_open = true;
        video_rtp = rtp;
    } else if (!video_open || rtp != video_rtp) {
        if (video_open) end_picture(false);
        video_open = false;
        return; // the beginning is missing
    }
    b += 4;
    len -= 4;
    if (rx.cur && !rx.cur_bad) {
        if (rx.cur->len + (size_t)len > rx.cap) rx.cur_bad = true;
        else {
            memcpy(rx.cur->data + rx.cur->len, b, (size_t)len);
            rx.cur->len += (size_t)len;
        }
    }
    if (marker) {
        end_picture(!rx.cur_bad);
        video_open = false;
    }
}

static void take_raw(const uint8_t *b, int len, uint32_t rtp, bool marker) {
    int group = rx.rgb ? 3 : 5, pixels = rx.rgb ? 1 : 2;
    size_t line = (size_t)rx.v.w / (size_t)pixels * (size_t)group, lines = (size_t)rx.v.h / (rx.v.interlaced ? 2 : 1);
    if (!video_open || rtp != video_rtp) {
        if (video_open) end_picture(false);
        int field = 0;
        if (rx.v.interlaced && len >= 8) field = b[4] & 0x80 ? 3 : 2;
        begin_picture(rtp, field);
        video_open = true;
        video_rtp = rtp;
    }
    struct { size_t len, row, at; } part[8];
    int n = 0, at = 2;
    for (bool more = true; more && n < 8; n++) {
        if (at + 6 > len) { rx.cur_bad = true; return; }
        part[n].len = get16(b + at);
        part[n].row = get16(b + at + 2) & 0x7fff;
        uint32_t offset = get16(b + at + 4);
        more = offset & 0x8000;
        part[n].at = (offset & 0x7fff) / (uint32_t)pixels * (size_t)group;
        at += 6;
    }
    for (int i = 0; i < n && rx.cur; i++) {
        if (part[i].len > (size_t)(len - at) || part[i].row >= lines || part[i].at + part[i].len > line) {
            rx.cur_bad = true;
            break;
        }
        memcpy(rx.cur->data + part[i].row * line + part[i].at, b + at, part[i].len);
        rx.cur_bytes += part[i].len;
        at += (int)part[i].len;
    }
    if (marker) {
        if (rx.cur) rx.cur->len = line * lines;
        end_picture(!rx.cur_bad && rx.cur_bytes == line * lines);
        video_open = false;
    }
}

static void take_coded(const uint8_t *b, int len, uint32_t rtp, bool marker) {
    if (rx.vs.anew && !video_open) rx.cur_bad = false; // the losses were of the sender before
    rx.vs.anew = false;
    if (video_open && rtp != video_rtp) { // a sender that does not mark the last packet
        end_picture(!rx.cur_bad && !rx.join.open);
        video_open = rx.cur_bad = false; // what was lost is taken for its end
    }
    if (!video_open) { // packets lost since the marked end of the last picture are the beginning of this one
        bool bad = rx.cur_bad;
        picture_t *p = begin_picture(rtp, 0);
        if (bad) rx.cur_bad = true;
        video_open = true;
        video_rtp = rtp;
        rx.join = (joined_t){.data = p ? p->data : NULL, .cap = rx.cap};
    }
    if (rx.cur && !rx.cur_bad && !join_coded(&rx.v, &rx.join, b, (size_t)len)) rx.cur_bad = true;
    if (rx.cur) {
        rx.cur->len = rx.join.len;
        rx.cur->start = rx.join.sps || (rx.join.key && rx.params_len);
    }
    if (marker) {
        end_picture(!rx.cur_bad && !rx.join.open);
        video_open = rx.cur_bad = false;
    }
}

// Four 10 bit values in five bytes back to planes.
static void unpack_raw(const uint8_t *b, uint8_t *out, int field) {
    size_t w = (size_t)rx.v.w, p = w * rx.v.h, step = field ? 2 : 1, lines = (size_t)rx.v.h / step, first = field == 3;
    if (rx.rgb) {
        for (size_t y = 0; y < lines; y++)
            for (size_t x = 0, o = (y * step + first) * w; x < w; x++, o++, b += 3) {
                out[2 * p + o] = b[0];
                out[o] = b[1];
                out[p + o] = b[2];
            }
        return;
    }
    uint16_t *Y = (uint16_t *)(void *)out, *U = Y + p, *V = U + p / 2;
    for (size_t y = 0; y < lines; y++) {
        size_t row = y * step + first;
        uint16_t *yy = Y + row * w, *u = U + row * (w / 2), *v = V + row * (w / 2);
        for (size_t x = 0; x < w / 2; x++, b += 5) {
            u[x] = (uint16_t)(b[0] << 2 | b[1] >> 6);
            yy[2 * x] = (uint16_t)((b[1] & 0x3f) << 4 | b[2] >> 4);
            v[x] = (uint16_t)((b[2] & 0x0f) << 6 | b[3] >> 2);
            yy[2 * x + 1] = (uint16_t)((b[3] & 3) << 8 | b[4]);
        }
    }
}

enum { OLD = 5 }; // so many old pictures in a row mean that the sender's clock went back a little

static int64_t tick(int64_t n) { return muldiv(n, SEC * (int64_t)rx.v.rd, rx.v.rn); }

static picture_t *next_picture(double seconds) {
    struct timespec until;
    clock_gettime(CLOCK_MONOTONIC, &until);
    until.tv_sec += (time_t)seconds + 1;
    picture_t *best = NULL;
    pthread_mutex_lock(&rx.m);
    for (;;) {
        for (int i = 0; i < rx.pictures; i++)
            if (rx.pic[i].state == 2 && (!best || rx.pic[i].order < best->order)) best = &rx.pic[i];
        if (best || pthread_cond_timedwait(&rx.ready, &rx.m, &until)) break;
    }
    if (best) best->state = 3;
    pthread_mutex_unlock(&rx.m);
    return best;
}

static void free_picture(picture_t *p) {
    pthread_mutex_lock(&rx.m);
    p->state = 0;
    pthread_mutex_unlock(&rx.m);
}

static jxs_decoder *decoder;

// Decodes into out. False: the picture is damaged; *changed: it has another format.
static bool decode(picture_t *p, uint8_t *out, bool *changed) {
    int first = p->field == 3, step = p->field ? 2 : 1;
    if (rx.raw) {
        unpack_raw(p->data, out, p->field);
        return true;
    }
    size_t n;
    jxs_info i;
    const uint8_t *c = jxs_codestream(p->data, p->len, &n);
    if (!c || !jxs_look(c, n, &i)) return false;
    if (i.w != rx.v.w || i.h * step != rx.v.h || strcmp(i.format, rx.rgb ? "444" : "422") || i.depth != (rx.rgb ? 8 : 10)) {
        complain("the picture is %dx%d %s %d bit, not as announced", i.w, i.h * step, i.format, i.depth);
        *changed = true;
        return false;
    }
    if (!decoder) {
        int cpus = (int)sysconf(_SC_NPROCESSORS_ONLN);
        if (!(decoder = jxs_decoder_open(c, n, cpus > 8 ? 8 : cpus))) return false;
    }
    return jxs_decode(decoder, c, n, out, first, step);
}

static void *write_video(void *arg) {
    uint8_t *out = arg; // holds the last picture, which fills gaps
    size_t size = input_size(&rx.v);
    int64_t limit = 10 * (int64_t)rx.v.rn / rx.v.rd + 1, field_time = 0;
    bool have = true; // out holds picture 0
    int old = 0; // pictures in a row that are older than the last one written
    while (!atomic_load(&stopping)) {
        int64_t at = atomic_load(&rx.frames);
        if (!have) {
            picture_t *p = next_picture(QUIET);
            if (!p) { complain("the source stopped sending"); break; }
            int64_t t = time_of(&rx.vs, p->rtp);
            int field = p->field;
            bool changed = false;
            // A damaged picture is noticed before out is written, so out still
            // holds the last good one for repeating.
            bool ok = decode(p, out, &changed);
            free_picture(p);
            if (changed) break;
            if (!ok) { atomic_fetch_add(&rx.broken, 1); continue; }
            atomic_fetch_add(&rx.good, 1);
            if (field == 2) { field_time = t; continue; } // the second field completes the picture
            if (field == 3 && field_time) t = field_time;
            field_time = 0;
            int64_t d = muldiv(2 * (t - atomic_load(&rx.origin)), rx.v.rn, SEC * (int64_t)rx.v.rd);
            at = (d + 1) >> 1; // the nearest picture number
            old = at < atomic_load(&rx.frames) - 1 ? old + 1 : 0;
            if (at < atomic_load(&rx.frames) - limit || at > atomic_load(&rx.frames) + limit || old >= OLD) {
                old = 0;
                // The sender's clock jumped: go on from here, the sound too.
                atomic_store(&rx.origin, t - muldiv(atomic_load(&rx.frames), SEC * (int64_t)rx.v.rd, rx.v.rn));
                at = atomic_load(&rx.frames);
            }
        }
        have = false;
        bool ok = true;
        while (ok && atomic_load(&rx.frames) <= at) {
            ok = write_full(rx.vfd, out, size);
            atomic_fetch_add(&rx.frames, 1);
        }
        if (!ok) break;
    }
    stop_ffmpeg();
    close(rx.vfd); // FFmpeg may be waiting to read from it
    return NULL;
}

// Hands H.264 or H.265 on with the time of every picture.
static void *write_coded(void *arg) {
    picture_t *p = arg; // the first one
    bool h265 = strcmp(rx.v.codec, "h265") == 0, first = true;
    uint8_t *out = malloc(ts_size(rx.cap + rx.params_len)), *whole = malloc(rx.cap + rx.params_len);
    int64_t last = -1;
    int old = 0;
    while (out && whole && !atomic_load(&stopping)) {
        if (!p && !(p = next_picture(QUIET))) { complain("the source stopped sending"); break; }
        int64_t t = time_of(&rx.vs, p->rtp), at = t - atomic_load(&rx.origin);
        old = !first && at <= last ? old + 1 : 0;
        if (at < last - 10 * SEC || at > last + 10 * SEC || old >= OLD) { // the sender's clock jumped: go on from here, the sound too
            at = last + tick(1);
            atomic_store(&rx.origin, t - at);
            old = 0;
        }
        const uint8_t *data = p->data;
        size_t len = p->len;
        if (p->start && rx.params_len) { // in every start, in case the stream does not repeat them
            memcpy(whole, rx.params, rx.params_len);
            memcpy(whole + rx.params_len, p->data, p->len);
            data = whole;
            len += rx.params_len;
        }
        // Order of decoding is the order of showing (TR-10-15), so a time that goes back is a fault.
        bool ok = true;
        if (first || at > last) {
            size_t n = put_ts(out, h265, data, len, (uint64_t)(at < 0 ? 0 : muldiv(at, VIDEO_CLOCK, SEC)) + VIDEO_CLOCK);
            ok = write_full(rx.vfd, out, n);
            last = at;
            atomic_fetch_add(&rx.frames, 1);
            atomic_fetch_add(&rx.good, 1);
        }
        first = false;
        free_picture(p);
        p = NULL;
        if (!ok) break;
    }
    stop_ffmpeg();
    close(rx.vfd);
    return NULL;
}

// Waits for a picture a decoder can start with.
static picture_t *first_unit(double seconds) {
    for (double end = now() + seconds; now() < end;) {
        picture_t *p = next_picture(1);
        if (!p) continue;
        if (!p->start) { free_picture(p); continue; }
        atomic_store(&rx.origin, time_of(&rx.vs, p->rtp));
        atomic_store(&rx.placed, true);
        return p;
    }
    return NULL;
}

// ---- sound ----

static void audio_lost(void) {}

static void take_audio(const uint8_t *b, int len, uint32_t rtp, bool marker) {
    (void)marker;
    if (!rx.has_video) offset_seen(&rx.as, rtp);
    pthread_mutex_lock(&rx.m);
    int next = (rx.sound_in + 1) % SOUNDS;
    if (next != rx.sound_out) { // full: FFmpeg does not read; the writer fills the gap later
        sound_t *q = &rx.sound[rx.sound_in];
        memcpy(q->data, b, (size_t)len);
        q->len = len;
        q->rtp = rtp;
        rx.sound_in = next;
        pthread_cond_signal(&rx.sound_ready);
    }
    pthread_mutex_unlock(&rx.m);
}

static bool next_sound(sound_t *into) {
    struct timespec until;
    clock_gettime(CLOCK_MONOTONIC, &until);
    until.tv_nsec += 100000000;
    if (until.tv_nsec >= SEC) { until.tv_nsec -= SEC; until.tv_sec++; }
    pthread_mutex_lock(&rx.m);
    bool ok = true;
    while (ok && rx.sound_in == rx.sound_out) ok = pthread_cond_timedwait(&rx.sound_ready, &rx.m, &until) == 0;
    if (ok) {
        *into = rx.sound[rx.sound_out];
        rx.sound_out = (rx.sound_out + 1) % SOUNDS;
    }
    pthread_mutex_unlock(&rx.m);
    return ok;
}

// ---- AES3 ----

// Undecoded sound takes a way of its own: a small FFmpeg decodes it, and what
// comes back is put where the burst was. For that all the sound waits LATE
// samples before the big FFmpeg gets it. The decoder starts with the first
// burst, so the picture goes on when a programme changes to Dolby and back.
enum { PLACE = 32768, LATE = 4096, DECODING = 64 }; // it may take 2 s to start
static struct {
    pthread_mutex_t m; // guards 'sound'
    int32_t sound[PLACE][2];
    aes3_t of[32]; // each pair of channels
    int64_t next;  // the sample after the last one that came
    int64_t hole;  // the sample after the last ones that are missing
    int64_t heard; // the last plain one, or the last burst nothing is expected from
    int64_t decoded; // the last one from the decoder, guarded as well
    uint32_t rtp;
    bool plain[32];
    int told;      // the kind of sound the server knows about, 0: plain, 32: unknown
    bool fine;     // and that it can be heard
} aes = {.m = PTHREAD_MUTEX_INITIALIZER, .told = -1};

static void tell_sound(int kind, bool fine) {
    if (kind == aes.told && fine == aes.fine) return;
    aes.told = kind;
    aes.fine = fine;
    emit("{\"event\":\"sound\",\"undecoded\":%d,\"decoded\":%s}", kind, fine ? "true" : "false");
}

// The pair of channels that is listened to, -1: none. Undecoded sound of
// others does not count.
static int chosen_pair(int from[2]) {
    sound_map(rx.a.channels, from);
    return from[0] >= 0 ? from[0] / 2 : from[1] >= 0 ? from[1] / 2 : -1;
}

static struct {
    pthread_mutex_t m;
    pid_t pid; // 0: it does not run
    int in, out;
    int64_t at[DECODING]; // of the bursts inside
    unsigned given, taken;
    double tried;
} dec = {.m = PTHREAD_MUTEX_INITIALIZER};

static void place_decoded(int64_t at, const int32_t *pcm, int n) {
    int from[2], pair = chosen_pair(from);
    pthread_mutex_lock(&aes.m);
    int64_t gone = atomic_load(&rx.samples);
    for (int i = 0; i < n; i++)
        for (int c = 0; c < 2 && at + i >= gone; c++)
            if (from[c] >= 0 && from[c] / 2 == pair) aes.sound[(at + i) % PLACE][c] = pcm[2 * i + from[c] % 2];
    if (at + n > gone) aes.decoded = at + n;
    pthread_mutex_unlock(&aes.m);
}

// Reads what the decoder makes. It ends with the decoder, and so does every
// burst that is still inside.
static void *read_decoder(void *arg) {
    static _Thread_local int32_t pcm[1536 * 2];
    int out = dec.out;
    (void)arg;
    while (read_full(out, pcm, sizeof pcm)) {
        pthread_mutex_lock(&dec.m);
        bool known = dec.taken != dec.given;
        int64_t at = dec.at[dec.taken % DECODING];
        if (known) dec.taken++;
        pthread_mutex_unlock(&dec.m);
        if (!known) break; // more than it got: nobody knows any more what belongs where
        place_decoded(at, pcm, 1536);
    }
    pthread_mutex_lock(&dec.m);
    kill(dec.pid, SIGKILL);
    waitpid(dec.pid, NULL, 0);
    close(dec.in);
    close(out);
    dec.pid = 0;
    pthread_mutex_unlock(&dec.m);
    return NULL;
}

static bool start_decoder(void) {
    pthread_t t;
    if (dec.pid) return true;
    if (now() - dec.tried < 2) return false;
    dec.tried = now();
    dec.given = dec.taken = 0;
    pid_t pid = start_coder(rx.decoder, &dec.in, &dec.out);
    if (pid < 0) return false;
    fcntl(dec.in, F_SETFL, O_NONBLOCK); // one that hangs must not hold up the rest
    dec.pid = pid;
    if (!pthread_create(&t, NULL, read_decoder, NULL)) return !pthread_detach(t);
    complain("cannot start a thread");
    exit(1);
}

static void decode_burst(const burst_t *t) {
    static uint8_t data[BURST_WORDS * 3], packed[DOLBY_PACKED];
    if (!rx.decoder || !burst_samples(t)) return;
    size_t n = dolby_pack(data, burst_bytes(t, data, sizeof data), packed);
    if (!n) return; // the decoder must give what is expected
    pthread_mutex_lock(&dec.m);
    if (start_decoder()) {
        if (dec.given - dec.taken < DECODING) dec.at[dec.given++ % DECODING] = t->at;
        else kill(dec.pid, SIGKILL);
        if (write(dec.in, packed, n) != (ssize_t)n) kill(dec.pid, SIGKILL);
    }
    pthread_mutex_unlock(&dec.m);
}

// Hands a burst to the sender around this program. It leaves it out when that
// one does not read. A pipe is full when its pages are, and those can be half empty.
static void pass_burst(const burst_t *t) {
    static int room;
    int used;
    size_t n = offsetof(burst_t, word) + (size_t)t->words * sizeof *t->word;
    if (!room) room = fcntl(BURST_FD, F_GETPIPE_SZ);
    if (ioctl(BURST_FD, FIONREAD, &used) || room / 2 - used < (int)n + 8192) return;
    write_full(BURST_FD, t, n);
}

static void take_burst(const burst_t *t) {
    int type = (int)burst_type(t), from[2], pair = chosen_pair(from);
    if (type != 0 && type != 2 && type != 3) { // these only fill, or tell the time
        bool can = burst_samples(t) && rx.decoder;
        if (type != aes.told) tell_sound(type, can);
        if (type != aes.told || !can) aes.heard = t->at;
    }
    if (rx.pass && from[0] == 2 * pair && from[1] == 2 * pair + 1) pass_burst(t); // else a person chose something else
    decode_burst(t);
}

// Gives FFmpeg the sound up to a sample, silence where there is none.
static bool play_aes3(int64_t to) {
    static int32_t out[480][2];
    for (int64_t at; (at = atomic_load(&rx.samples)) < to;) {
        int n = to - at < 480 ? (int)(to - at) : 480;
        pthread_mutex_lock(&aes.m);
        for (int i = 0; i < n; i++) {
            int32_t *p = aes.sound[(at + i) % PLACE];
            memcpy(out[i], p, sizeof out[i]);
            memset(p, 0, sizeof out[i]);
        }
        atomic_fetch_add(&rx.samples, n);
        pthread_mutex_unlock(&aes.m);
        if (!write_full(rx.afd, out, (size_t)n * sizeof *out)) return false;
    }
    return true;
}

// Takes the samples of a packet, the first of which plays at 'at'.
static bool take_aes3(int64_t at, const uint8_t *b, int n) {
    int ch = rx.a.channels, from[2], pair = chosen_pair(from);
    if (!play_aes3(at - LATE)) return false; // after a jump the places would not reach that far
    if (at != aes.next) aes.hole = aes.heard = at;
    for (int p = 0; p < ch / 2; p++) aes.of[p].burst = p == pair ? take_burst : NULL;
    for (int i = 0; i < n; i++, at++) {
        bool plain[32];
        for (int p = 0; p < ch / 2; p++) plain[p] = aes3_take(&aes.of[p], get32(b + (i * ch + 2 * p) * 4), get32(b + (i * ch + 2 * p + 1) * 4), at);
        pthread_mutex_lock(&aes.m);
        int64_t gone = atomic_load(&rx.samples);
        for (int c = 0; c < 2 && at >= gone; c++) {
            if (from[c] < 0) continue;
            int p = from[c] / 2;
            if (plain[p]) aes.sound[at % PLACE][c] = (int32_t)(get32(b + (i * ch + from[c]) * 4) << 8);
            else if (aes.plain[p] && aes.hole > gone) // no sound since then: the first words of a burst were among the missing ones
                for (int64_t k = aes.hole; k < at; k++) aes.sound[k % PLACE][c] = 0;
        }
        pthread_mutex_unlock(&aes.m);
        memcpy(aes.plain, plain, sizeof plain);
    }
    aes.next = at;
    if (n && pair >= 0) {
        pthread_mutex_lock(&aes.m);
        int64_t decoded = aes.decoded;
        pthread_mutex_unlock(&aes.m);
        if (aes.plain[pair]) {
            aes.heard = at;
            tell_sound(0, true);
        } else if (at - (decoded > aes.heard ? decoded : aes.heard) > 3 * AUDIO_CLOCK) tell_sound(aes.told > 0 ? aes.told : 32, false);
        else if (aes.told > 0 && decoded > aes.heard) tell_sound(aes.told, true);
    }
    return play_aes3(at - LATE);
}

static bool pad_sound(int64_t to) {
    if (rx.a.aes3) return play_aes3(to);
    static const int32_t zeros[480 * 64];
    while (atomic_load(&rx.samples) < to) {
        int64_t n = to - atomic_load(&rx.samples);
        if (n > 480) n = 480;
        if (!write_full(rx.afd, zeros, (size_t)(n * rx.outs) * 4)) return false;
        atomic_fetch_add(&rx.samples, n);
    }
    return true;
}

// Fills in silence once the sound is 200 ms behind the picture: behind what
// arrived, not what FFmpeg took, because it does not take the second picture
// before it has seen the first sound.
static bool fill_silence(void) {
    int64_t have = atomic_load(&rx.samples);
    int64_t due = muldiv(atomic_load(&rx.newest) - atomic_load(&rx.origin) + tick(1), AUDIO_CLOCK, SEC);
    if (due > have + 10 * AUDIO_CLOCK) return true; // the picture's clock jumped; its thread finds the new place
    return have >= due - AUDIO_CLOCK / 5 || pad_sound(due - AUDIO_CLOCK / 10);
}

static void *write_audio(void *arg) {
    (void)arg;
    static sound_t s;
    static int32_t out[SLOT];
    int ch = rx.a.channels, bytes = rx.a.aes3 ? 4 : rx.a.bits / 8;
    double quiet = now(), fits = now(), moved = 0;
    int64_t shift = 0, seen = 0; // shift: for sound whose clock has nothing to do with the picture's
    while (!atomic_load(&stopping)) {
        int64_t have = atomic_load(&rx.samples);
        if (rx.a.aes3 && aes.next > have) have = aes.next;
        if (!next_sound(&s)) {
            if (rx.has_video) {
                if (!fill_silence()) break;
            } else if (now() - quiet > QUIET) {
                complain("the source stopped sending");
                break;
            }
            continue;
        }
        quiet = now();
        int64_t t = time_of(&rx.as, s.rtp) + shift;
        if (!atomic_load(&rx.placed)) {
            if (rx.has_video) continue;
            atomic_store(&rx.origin, t);
            atomic_store(&rx.placed, true);
        }
        if (rx.has_video) {
            int64_t newest = atomic_load(&rx.newest), off = t - newest;
            if (newest != seen) { seen = newest; moved = now(); }
            if (llabs(off) > (shift ? SEC / 4 : 2 * SEC) && now() - moved < 1) {
                // Pictures arrive, and the sound belongs seconds away from them.
                // A jump of the clock is over soon. Otherwise the two come from
                // devices with clocks of their own, or only one sends reports:
                // then the arrival decides. Such clocks also drift apart later.
                if (shift || now() - fits > 3) shift -= off;
                if (!fill_silence()) break;
                continue;
            }
        }
        int n = s.len / (ch * bytes), skip = 0;
        if (rx.a.aes3 && s.rtp != aes.rtp) { // a burst with a hole is of no use, and what follows keeps its place
            int64_t hole = (int32_t)(s.rtp - aes.rtp);
            for (int p = 0; p < ch / 2; p++) {
                if (hole > 0 && hole < AUDIO_CLOCK) aes3_lost(&aes.of[p]);
                else aes3_reset(&aes.of[p]);
            }
            if (aes.next && hole > 0 && hole < AUDIO_CLOCK && aes.next + hole > have) have = aes.next + hole;
        }
        aes.rtp = s.rtp + (uint32_t)n;
        int64_t at = muldiv(t - atomic_load(&rx.origin), AUDIO_CLOCK, SEC), d = at - have;
        if (d > 10 * AUDIO_CLOCK || d < -10 * AUDIO_CLOCK) {
            if (rx.has_video) { // the picture thread moves the origin when it sees the jump
                if (!fill_silence()) break;
                continue;
            }
            atomic_store(&rx.origin, t - muldiv(have, SEC, AUDIO_CLOCK));
        } else if (d > AUDIO_CLOCK / 500) {
            if (rx.a.aes3) have = at;
            else if (!pad_sound(at)) break;
        } else if (d < -AUDIO_CLOCK / 500) {
            skip = -d < n ? (int)-d : n;
            for (int p = 0; rx.a.aes3 && p < ch / 2; p++) aes3_lost(&aes.of[p]);
        } // within 2 ms the packet simply comes next
        fits = now();
        if (rx.a.aes3) {
            if (!take_aes3(have, s.data + skip * ch * bytes, n - skip)) break;
            continue;
        }
        int k = 0;
        int from[2];
        sound_map(ch, from);
        for (int i = skip; i < n; i++)
            for (int c = 0; c < rx.outs; c++) {
                int of = rx.a.mapped ? from[c] : c;
                const uint8_t *p = s.data + (i * ch + (of < 0 ? 0 : of)) * bytes;
                out[k++] = of < 0 ? 0 : (int32_t)((uint32_t)p[0] << 24 | (uint32_t)p[1] << 16 | (bytes == 3 ? (uint32_t)p[2] << 8 : 0));
            }
        if (k && !write_full(rx.afd, out, (size_t)k * 4)) break;
        atomic_fetch_add(&rx.samples, n - skip);
    }
    stop_ffmpeg();
    close(rx.afd);
    return NULL;
}

// ---- ancillary data ----

// Only the sender around this program wants it. The picture never waits for
// it: what that one does not read at once is lost.
static anc_t anc;

static void pass_data(const uint8_t *packet, int len) {
    if (len) memcpy(anc.b, packet, (size_t)len);
    anc.len = len;
    if (write(DATA_FD, &anc, sizeof anc) < 0) return;
}

static void data_lost(void) {}

static void take_data(const uint8_t *b, int len, uint32_t rtp, bool marker) {
    (void)marker;
    if (!rx.pass_data || !atomic_load(&rx.placed) || now() < atomic_load(&rx.data_shut)) return;
    int64_t t = time_of(&rx.ds, rtp), newest = atomic_load(&rx.newest);
    if (llabs(t - newest) > 2 * SEC) t = newest; // from a device with a clock of its own
    else if (len >= ANC_HEAD && b[5] >> 6 == 3) t -= tick(1) / 2; // the second field belongs to the same picture
    anc.at = t - atomic_load(&rx.origin);
    if (!anc_take(b, len, pass_data)) pass_data(NULL, 0);
}

// ---- running ----

static bool open_stream(stream_t *s, const path_t *path, int paths, int slots) {
    pthread_t t;
    pthread_mutex_init(&s->m, NULL);
    if (paths == 2 || s->fec) return open_merged(s, path, paths, slots);
    s->pt = path->pt;
    s->fd = open_receiver(path, 0, false);
    s->report_fd = open_receiver(path, 1, false);
    s->slots = calloc(SLOTS, sizeof *s->slots);
    return s->fd >= 0 && s->report_fd >= 0 && s->slots &&
           !pthread_create(&t, NULL, receive_reports, s) && !pthread_create(&t, NULL, receive_packets, s);
}

static bool open_streams(video_t *v, audio_t *a, data_t *d) {
    pthread_condattr_t steady; // nobody can set this clock
    pthread_condattr_init(&steady);
    pthread_condattr_setclock(&steady, CLOCK_MONOTONIC);
    pthread_cond_init(&rx.ready, &steady);
    pthread_cond_init(&rx.sound_ready, &steady);
    if (v) {
        rx.has_video = true;
        rx.v = *v;
        rx.raw = strcmp(v->codec, "raw") == 0;
        rx.rgb = strcmp(v->sampling, "RGB") == 0;
        snprintf(rx.v.input, sizeof rx.v.input, "%s", rx.rgb ? "gbrp" : "yuv422p10le");
        rx.coded = is_coded(v);
        size_t p = (size_t)v->w * v->h;
        rx.cap = rx.coded ? 4 << 20 : rx.raw ? p * 3 : p * 2; // JPEG XS: up to 16 bit per pixel
        rx.pictures = rx.coded ? UNITS : PICTURES; // of these every one is needed
        for (int i = 0; i < rx.pictures; i++)
            if (!(rx.pic[i].data = malloc(rx.cap + 64))) return false;
        rx.vs = (stream_t){.video = true, .clock = VIDEO_CLOCK, .patience = 64,
                           .take = rx.coded ? take_coded : rx.raw ? take_raw : take_jxs, .lost = video_lost,
                           .fec = v->fec, .pep = v->pep, .codec = rx.v.codec};
    }
    if (a) {
        rx.has_audio = true;
        rx.a = *a;
        rx.outs = a->mapped || a->aes3 ? 2 : a->channels;
        for (int p = 0; a->aes3 && p < a->channels / 2; p++) aes3_reset(&aes.of[p]);
        if (!(rx.sound = calloc(SOUNDS, sizeof *rx.sound))) return false;
        rx.as = (stream_t){.clock = AUDIO_CLOCK, .patience = 8, .take = take_audio, .lost = audio_lost, .fec = a->fec, .pep = a->pep, .codec = ""};
    }
    if (d) { // there is hardly more than a packet for each picture: do not wait long for a missing one
        rx.has_data = true;
        rx.ds = (stream_t){.clock = VIDEO_CLOCK, .patience = 1, .take = take_data, .lost = data_lost, .fec = d->fec, .pep = d->pep, .codec = "smpte291"};
    }
    pthread_t t;
    return (!v || open_stream(&rx.vs, v->path, v->paths, video_slots(v))) && (!a || open_stream(&rx.as, a->path, a->paths, 512)) &&
           (!d || open_stream(&rx.ds, d->path, d->paths, 512)) &&
           !pthread_create(&t, NULL, report_health, NULL);
}

static void watch(void) {
    static double told;
    if (now() - told < 5) return;
    told = now();
    int64_t low = atomic_exchange(&rx.min_offset, INT64_MAX), high = atomic_exchange(&rx.max_offset, INT64_MIN);
    if (low > high) low = high = 0;
    emit("{\"event\":\"stats\",\"received\":%lld,\"lost\":%lld,\"repaired\":%lld,\"broken\":%lld,\"skipped\":%lld,\"frames\":%lld,\"samples\":%lld,"
         "\"min_offset_us\":%lld,\"max_offset_us\":%lld}",
         atomic_load(&rx.vs.received) + atomic_load(&rx.as.received), atomic_load(&rx.vs.lost_packets) + atomic_load(&rx.as.lost_packets),
         atomic_load(&rx.vs.repaired) + atomic_load(&rx.as.repaired), atomic_load(&rx.broken), atomic_load(&rx.skipped),
         atomic_load(&rx.frames), atomic_load(&rx.samples), (long long)(low / 1000), (long long)(high / 1000));
    if (rx.has_video) tell_paths("video", &rx.vs);
    if (rx.has_audio) tell_paths("audio", &rx.as);
    if (rx.has_data) tell_paths("data", &rx.ds);
}

// Waits for the first good picture; the second field of an interlaced one completes it.
static uint8_t *first_picture(double seconds) {
    uint8_t *out = calloc(1, input_size(&rx.v));
    double end = now() + seconds;
    int64_t t = 0;
    while (out && now() < end) {
        picture_t *p = next_picture(1);
        if (!p) continue;
        bool changed = false, ok = decode(p, out, &changed);
        int field = p->field;
        int64_t at = time_of(&rx.vs, p->rtp);
        free_picture(p);
        if (changed) break;
        if (!ok) continue;
        atomic_fetch_add(&rx.good, 1);
        if (field == 2) { t = at; continue; }
        if (field == 3 && !t) continue;
        atomic_store(&rx.origin, field == 3 ? t : at);
        atomic_store(&rx.placed, true);
        return out;
    }
    free(out);
    return NULL;
}

static void no_signal(void) {
    bool sealed = rx.vs.pep && atomic_load(&rx.vs.received) > 0;
    complain(sealed ? "the pictures arrive but cannot be decrypted, the key may be another one" : "no signal");
}

int run_probe(video_t *v, audio_t *a) {
    if (!open_streams(v, a, NULL)) return 1;
    bool picture = v && (rx.coded ? first_unit(7) != NULL : first_picture(5) != NULL); // a start every 5 seconds
    double end = now() + (picture ? 1 : 3);
    while (a && atomic_load(&rx.as.last) == 0 && now() < end) usleep(50000);
    bool sound = atomic_load(&rx.as.last) != 0;
    if (!picture && (v || !sound)) { no_signal(); return 1; } // with a wrong key the sound arrives as noise
    emit("{\"video\":%s,\"audio\":%s}", picture ? "true" : "false", sound ? "true" : "false");
    return 0;
}

int run_receive(video_t *v, audio_t *a, data_t *d, const uint8_t *params, size_t params_len, char **decoder, bool pass, bool pass_data, int argc, char **argv) {
    if ((rx.pass = pass) && fcntl(BURST_FD, F_SETFD, FD_CLOEXEC)) { complain("--pass needs descriptor %d", BURST_FD); return 2; }
    // A packet is so small that the pipe takes it as a whole or not at all.
    if ((rx.pass_data = pass_data) && (fcntl(DATA_FD, F_SETFD, FD_CLOEXEC) || fcntl(DATA_FD, F_SETFL, O_NONBLOCK))) {
        complain("--pass-data needs descriptor %d", DATA_FD);
        return 2;
    }
    rx.decoder = decoder;
    rx.params = params;
    rx.params_len = params_len;
    if (!open_streams(v, a, d)) return 1;
    void *first = NULL;
    if (v && !(first = is_coded(v) ? (void *)first_unit(15) : first_picture(15))) { no_signal(); return 1; }
    for (double end = now() + 15; !v && atomic_load(&rx.as.last) == 0; usleep(20000))
        if (now() > end) { complain("no signal"); return 1; }

    char size[32], rate[32], chans[16];
    snprintf(size, sizeof size, "%dx%d", rx.v.w, rx.v.h);
    snprintf(rate, sizeof rate, "%d/%d", rx.v.rn, rx.v.rd);
    snprintf(chans, sizeof chans, "%d", rx.outs);
    // FFmpeg knows the formats, so it must not read ahead to study them.
    const char *vin[] = {"-probesize", "32", "-analyzeduration", "0", "-f", "rawvideo", "-pix_fmt", rx.v.input, "-video_size", size,
                         "-framerate", rate, "-thread_queue_size", "16", "-i", "pipe:5"};
    const char *ain[] = {"-probesize", "32", "-analyzeduration", "0", "-f", "s32le", "-ar", "48000", "-ac", chans,
                         "-thread_queue_size", "256", "-i", "pipe:6"};
    const char *cin[] = {"-probesize", "2000000", "-analyzeduration", "1000000", "-f", "mpegts", "-i", "pipe:5"};
    const char **in = rx.coded ? cin : vin;
    size_t in_count = rx.coded ? sizeof cin / sizeof *cin : sizeof vin / sizeof *vin;
    char **args = calloc((size_t)argc + 32, sizeof *args);
    if (!args) return 1;
    int k = 0, found = 0;
    for (int i = 0; i < argc; i++) {
        if (strcmp(argv[i], "@TR10_INPUT@")) { args[k++] = argv[i]; continue; }
        if (found++) continue;
        for (size_t j = 0; v && j < in_count; j++) args[k++] = (char *)in[j];
        for (size_t j = 0; a && j < sizeof ain / sizeof *ain; j++) args[k++] = (char *)ain[j];
    }
    if (found != 1) { complain("the FFmpeg arguments need @TR10_INPUT@ once"); return 2; }
    signal(SIGPIPE, SIG_IGN); // a write to a closed pipe then just fails
    int fds[2];
    if (!start_ffmpeg(args, true, (const int[]){5, 6}, fds, 2)) return 1;
    pthread_t t;
    rx.vfd = fds[0];
    rx.afd = fds[1];
    if (!v) close(rx.vfd);
    if (!a) close(rx.afd);
    if ((v && pthread_create(&t, NULL, rx.coded ? write_coded : write_video, first)) || (a && pthread_create(&t, NULL, write_audio, NULL))) return 1;
    int code = wait_ffmpeg(watch);
    fflush(NULL);
    _exit(code); // the threads use memory that ends with the program
}
