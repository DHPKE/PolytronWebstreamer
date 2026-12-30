// The clock, the sockets, and the RTP and RTCP formats of VSF TR-10-1, -2, -3, -11 and -15.
#define _GNU_SOURCE
#include "bridge.h"
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <sched.h>
#include <stdio.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/timex.h>
#include <time.h>
#include <unistd.h>

int64_t muldiv(int64_t a, int64_t b, int64_t c) {
    __int128 p = (__int128)a * b;
    __int128 q = p / c;
    if (p % c < 0) q--;
    return (int64_t)q;
}

// ---- clock ----

// The internal clock is a line through one known point: tai0 at mono0, with
// the given rate. Free running, the line never changes. With a PTP hardware
// clock a thread measures it again five times a second.
static struct {
    pthread_mutex_t m;
    int64_t mono0, tai0;
    double rate; // clock nanoseconds per monotonic nanosecond, minus 1
    int fd;
} clk = {.m = PTHREAD_MUTEX_INITIALIZER, .fd = -1};
static atomic_uint clk_generation;

int64_t mono(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return t.tv_sec * SEC + t.tv_nsec;
}

int64_t clock_tai(void) {
    int64_t m = mono();
    pthread_mutex_lock(&clk.m);
    int64_t d = m - clk.mono0, t = clk.tai0 + d + (int64_t)((double)d * clk.rate);
    pthread_mutex_unlock(&clk.m);
    return t;
}

int64_t clock_to_mono(int64_t tai) {
    pthread_mutex_lock(&clk.m);
    int64_t d = tai - clk.tai0, m = clk.mono0 + d - (int64_t)((double)d * clk.rate);
    pthread_mutex_unlock(&clk.m);
    return m;
}

unsigned clock_generation(void) { return atomic_load(&clk_generation); }

// Reads the hardware clock between two looks at the monotonic one; the
// quickest of five tries is the most exact.
static bool read_phc(int fd, int64_t *m, int64_t *tai) {
    int64_t best = INT64_MAX;
    for (int i = 0; i < 5; i++) {
        struct timespec t;
        int64_t a = mono();
        if (clock_gettime((clockid_t)((~(unsigned)fd << 3) | 3), &t)) return false;
        int64_t b = mono();
        if (b - a >= best) continue;
        best = b - a;
        *m = a + (b - a) / 2;
        *tai = t.tv_sec * SEC + t.tv_nsec;
    }
    return true;
}

static void *follow_phc(void *arg) {
    int fd = (int)(intptr_t)arg;
    int64_t m1 = 0, t1 = 0; // an older point, for the rate
    for (;;) {
        usleep(200000);
        int64_t m, t;
        if (!read_phc(fd, &m, &t)) continue;
        pthread_mutex_lock(&clk.m);
        int64_t d = m - clk.mono0, expected = clk.tai0 + d + (int64_t)((double)d * clk.rate);
        bool jumped = t - expected > SEC / 1000 || expected - t > SEC / 1000;
        if (jumped || !m1) { m1 = m; t1 = t; }
        if (jumped) clk.rate = 0;
        else if (m - m1 >= SEC) {
            clk.rate = (double)((t - t1) - (m - m1)) / (double)(m - m1);
            m1 = m; t1 = t;
        }
        clk.mono0 = m;
        clk.tai0 = t;
        pthread_mutex_unlock(&clk.m);
        if (jumped) atomic_fetch_add(&clk_generation, 1);
    }
    return NULL;
}

bool clock_open(const char *phc) {
    if (phc && *phc) {
        int fd = open(phc, O_RDONLY | O_CLOEXEC);
        int64_t m, t;
        if (fd < 0 || !read_phc(fd, &m, &t)) {
            complain("cannot read the PTP clock %s: %s", phc, strerror(errno));
            if (fd >= 0) close(fd);
            return false;
        }
        clk.mono0 = m;
        clk.tai0 = t;
        clk.fd = fd;
        pthread_t p;
        return pthread_create(&p, NULL, follow_phc, (void *)(intptr_t)fd) == 0;
    }
    // The system clock is looked at once: a later correction by NTP must not
    // disturb streams that are running.
    struct timespec r;
    struct timex x = {0};
    int offset = adjtimex(&x) >= 0 && x.tai > 0 ? x.tai : 37;
    clk.mono0 = mono();
    clock_gettime(CLOCK_REALTIME, &r);
    clk.tai0 = (r.tv_sec + offset) * SEC + r.tv_nsec;
    return true;
}

void sleep_until(int64_t tai) {
    int64_t m = clock_to_mono(tai), latest = mono() + SEC; // a jumping clock must not put a thread to sleep for years
    if (m > latest) m = latest;
    struct timespec t = {.tv_sec = m / SEC, .tv_nsec = m % SEC};
    while (clock_nanosleep(CLOCK_MONOTONIC, TIMER_ABSTIME, &t, NULL) == EINTR) {}
}

void realtime(int priority) {
    struct sched_param p = {.sched_priority = priority};
    prctl(PR_SET_TIMERSLACK, 1000UL);
    pthread_setschedparam(pthread_self(), SCHED_FIFO, &p);
}

// ---- sockets ----

int open_sender(const net_t *n, const path_t *p, int port_offset, int dscp, bool quiet) {
    int fd = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    int tos = dscp << 2, buf = 4 << 20;
    unsigned char ttl = (unsigned char)n->ttl;
    // All streams leave from the same port, which NMOS names to controllers;
    // the error correction uses that of its stream (ST 2022-5 section 7.2).
    struct sockaddr_in from = {.sin_family = AF_INET, .sin_addr = p->ifaddr, .sin_port = htons((uint16_t)(SOURCE_PORT + port_offset % 2))}, dst = p->to;
    int on = 1;
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof on);
    dst.sin_port = htons((uint16_t)(ntohs(p->to.sin_port) + port_offset));
    setsockopt(fd, IPPROTO_IP, IP_TOS, &tos, sizeof tos);
    setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &buf, sizeof buf);
    setsockopt(fd, IPPROTO_IP, IP_TTL, &n->ttl, sizeof n->ttl);
    if (setsockopt(fd, IPPROTO_IP, IP_MULTICAST_TTL, &ttl, sizeof ttl) ||
        setsockopt(fd, IPPROTO_IP, IP_MULTICAST_IF, &p->ifaddr, sizeof p->ifaddr) ||
        bind(fd, (struct sockaddr *)&from, sizeof from) || connect(fd, (struct sockaddr *)&dst, sizeof dst)) {
        if (!quiet) complain("cannot send from %s: %s", inet_ntoa(p->ifaddr), strerror(errno));
        close(fd);
        return -1;
    }
    return fd;
}

int open_receiver(const path_t *p, int port_offset, bool quiet) {
    int fd = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    int on = 1, off = 0, buf = 16 << 20;
    struct sockaddr_in at = p->to;
    at.sin_port = htons((uint16_t)(ntohs(p->to.sin_port) + port_offset));
    bool multicast = IN_MULTICAST(ntohl(p->to.sin_addr.s_addr));
    if (!multicast) at.sin_addr = p->ifaddr;
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof on);
    if (setsockopt(fd, SOL_SOCKET, SO_RCVBUFFORCE, &buf, sizeof buf)) setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &buf, sizeof buf);
    setsockopt(fd, IPPROTO_IP, IP_MULTICAST_ALL, &off, sizeof off);
    int bad = bind(fd, (struct sockaddr *)&at, sizeof at);
    if (!bad && multicast && p->source.s_addr) {
        struct ip_mreq_source r = {.imr_multiaddr = at.sin_addr, .imr_interface = p->ifaddr, .imr_sourceaddr = p->source};
        bad = setsockopt(fd, IPPROTO_IP, IP_ADD_SOURCE_MEMBERSHIP, &r, sizeof r);
    } else if (!bad && multicast) {
        struct ip_mreq r = {.imr_multiaddr = at.sin_addr, .imr_interface = p->ifaddr};
        bad = setsockopt(fd, IPPROTO_IP, IP_ADD_MEMBERSHIP, &r, sizeof r);
    }
    if (bad) {
        if (!quiet) complain("cannot receive %s: %s", inet_ntoa(at.sin_addr), strerror(errno));
        close(fd);
        return -1;
    }
    return fd;
}

// ---- RTP and RTCP ----

void put16(uint8_t *p, uint32_t v) { p[0] = (uint8_t)(v >> 8); p[1] = (uint8_t)v; }
void put32(uint8_t *p, uint32_t v) { put16(p, v >> 16); put16(p + 2, v); }
uint32_t get16(const uint8_t *p) { return (uint32_t)p[0] << 8 | p[1]; }
uint32_t get32(const uint8_t *p) { return get16(p) << 16 | get16(p + 2); }

static struct {
    pthread_mutex_t m;
    char refclk[65], mediaclk[13];
    uint8_t version;
} info = {.m = PTHREAD_MUTEX_INITIALIZER, .mediaclk = "direct=0", .version = 1};

void info_clock(const char *refclk, const char *mediaclk) {
    pthread_mutex_lock(&info.m);
    bool changed = false;
    if (refclk && strncmp(refclk, info.refclk, 64)) {
        changed = info.refclk[0] != 0;
        memset(info.refclk, 0, sizeof info.refclk);
        snprintf(info.refclk, sizeof info.refclk, "%s", refclk);
    }
    if (mediaclk && strncmp(mediaclk, info.mediaclk, 12)) {
        memset(info.mediaclk, 0, sizeof info.mediaclk);
        snprintf(info.mediaclk, sizeof info.mediaclk, "%s", mediaclk);
    }
    if (changed) info.version++;
    pthread_mutex_unlock(&info.m);
}

static void put_text(uint8_t *p, const char *s, size_t size) {
    size_t n = strnlen(s, size);
    memset(p, 0, size);
    memcpy(p, s, n);
}

// TR-10-2 section 10; the same content with type 3 for compressed pictures (TR-10-11 section 12).
size_t video_block(uint8_t *b, const video_t *v, uint16_t ppih, uint16_t plev) {
    bool raw = strcmp(v->codec, "raw") == 0;
    put16(b, raw ? 0x0001 : is_coded(v) ? 0x0005 : 0x0003); // the last from TR-10-7 section 12
    put16(b + 2, 22);
    put_text(b + 4, v->sampling, 16);
    b[20] = (uint8_t)(v->depth & 0x7f);
    b[21] = (uint8_t)((raw ? 0x80 : 0) | (v->interlaced ? 0x40 : 0)); // general packing mode, interlaced
    b[22] = b[23] = 1;                                                // square pixels
    put_text(b + 24, v->range, 12);
    put_text(b + 36, v->colorimetry, 20);
    put_text(b + 56, v->tcs, 16);
    put16(b + 72, (uint32_t)v->w);
    put16(b + 74, (uint32_t)v->h);
    put32(b + 76, (uint32_t)v->rn << 10 | (uint32_t)v->rd);
    // Without a cable as the source there is no blanking (TR-10-9): the pixel clock is the pixels per second.
    uint64_t clock = (uint64_t)muldiv((int64_t)v->w * v->h, v->rn, v->rd);
    put32(b + 80, (uint32_t)(clock >> 32));
    put32(b + 84, (uint32_t)clock);
    put16(b + 88, (uint32_t)v->w);
    put16(b + 90, (uint32_t)v->h);
    if (strcmp(v->codec, "jxs")) return 92;
    // TR-10-15 part 1, section 9.
    put16(b + 92, 0x0008);
    put16(b + 94, 2);
    put16(b + 96, 0x8000); // T=1: sent in order; P=0: codestream packetization
    put16(b + 98, ppih);
    put16(b + 100, plev);
    put16(b + 102, 0);
    return 104;
}

// TR-10-3 section 11.
size_t audio_block(uint8_t *b, const audio_t *a) {
    size_t n = strnlen(a->order, sizeof a->order), words = (n + 3) / 4;
    put16(b, a->aes3 ? 0x0004 : 0x0002); // TR-10-12 section 10
    put16(b + 2, (uint32_t)(5 + words - 1));
    put32(b + 4, AUDIO_CLOCK);
    b[8] = (uint8_t)a->bits;
    b[9] = (uint8_t)a->channels;
    put16(b + 10, (uint32_t)a->ptime_us);
    put32(b + 12, AUDIO_CLOCK);
    put32(b + 16, (uint32_t)words);
    put_text(b + 20, a->order, words * 4);
    return 20 + words * 4;
}

size_t build_report(uint8_t *b, uint32_t ssrc, int64_t tai, uint32_t rtp, uint32_t packets, uint32_t octets,
                    const uint8_t *media, size_t media_len, uint8_t changes, const char *cname) {
    size_t block = 84 + media_len, n = 28 + block;
    b[0] = 0x80;
    b[1] = 200;
    put16(b + 2, (uint32_t)(n / 4 - 1));
    put32(b + 4, ssrc);
    put32(b + 8, (uint32_t)(tai / SEC)); // seconds and nanoseconds, not an NTP fraction
    put32(b + 12, (uint32_t)(tai % SEC));
    put32(b + 16, rtp);
    put32(b + 20, packets);
    put32(b + 24, octets);
    put16(b + 28, 0x5831);
    put16(b + 30, (uint32_t)(block / 4 - 1));
    pthread_mutex_lock(&info.m);
    put32(b + 32, (uint32_t)(uint8_t)(info.version + changes) << 24);
    put_text(b + 36, info.refclk, 64);
    put_text(b + 100, info.mediaclk, 12);
    pthread_mutex_unlock(&info.m);
    memcpy(b + 112, media, media_len);
    if (!cname) return n;
    // SDES: SSRC, CNAME, at least one zero byte, up to a full word.
    uint8_t *s = b + n;
    size_t c = strlen(cname), size = (8 + 2 + c + 1 + 3) / 4 * 4;
    memset(s, 0, size);
    s[0] = 0x81;
    s[1] = 202;
    put16(s + 2, (uint32_t)(size / 4 - 1));
    put32(s + 4, ssrc);
    s[8] = 1;
    s[9] = (uint8_t)c;
    memcpy(s + 10, cname, c);
    return n + size;
}

// The kind of protection a report names: HDCP (TR-10-5 section 16) or privacy
// encryption (TR-10-13 section 22), unless that is expected. A sender may
// start it at any time.
const char *protection(const uint8_t *b, size_t n, bool privacy) {
    if (n < 116 || get16(b + 28) != 0x5831) return NULL;
    size_t end = 32 + 4 * (size_t)get16(b + 30), at = 112;
    if (end > n) end = n;
    while (at + 4 <= end) {
        if (get16(b + at) == 0x0010) return "HDCP";
        if (get16(b + at) == 0x0011 && !privacy) return "privacy encryption";
        at += 4 + 4 * (size_t)get16(b + at + 2);
    }
    return NULL;
}

bool parse_report(const uint8_t *b, size_t n, uint32_t *ssrc, int64_t *tai, uint32_t *rtp) {
    if (n < 28 || b[0] >> 6 != 2 || b[1] != 200) return false;
    *ssrc = get32(b + 4);
    *tai = (int64_t)get32(b + 8) * SEC;
    uint32_t low = get32(b + 12);
    // With the info block the low word holds nanoseconds, otherwise an NTP fraction (RFC 3550).
    bool nanoseconds = n >= 32 && get16(b + 28) == 0x5831;
    if (nanoseconds && low >= SEC) return false;
    *tai += nanoseconds ? (int64_t)low : (int64_t)(((uint64_t)low * (uint64_t)SEC) >> 32);
    *rtp = get32(b + 16);
    return true;
}
