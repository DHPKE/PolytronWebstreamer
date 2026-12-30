// Error correction (VSF TR-10-6, draft of 2023, with the packets of SMPTE
// ST 2022-5): a second stream, two ports above the first, carries the XOR of
// groups of packets, so a receiver works out a missing one by itself.
//
// Profile A knows two patterns. From 32 packets a millisecond on, 32 packets
// are a matrix of two columns: number 0, 2, 4 … and number 1, 3, 5 …, and each
// column has one packet that repairs it, so two lost ones in a row come back.
// A slower stream has one for every packet, which is a copy.
//
// It works on packets as they are on the network, also encrypted ones.
// Nothing here looks at a clock or a socket.
#include "bridge.h"
#include <stdlib.h>
#include <string.h>
#include <sys/random.h>

enum { SLOT = 1600, HEAD = 12 + 16, COLUMNS = 2, ROWS = 16, MATRIX = COLUMNS * ROWS, FIRST = 4, READY = 16, HELD = 32 };

static void mix(uint8_t *to, const uint8_t *from, size_t n) {
    for (size_t i = 0; i < n; i++) to[i] ^= from[i];
}

// ---- sending ----

typedef struct {
    uint8_t b[HEAD + SLOT]; // RTP header, the header of ST 2022-5, XOR of the payloads
    size_t len;
    int after; // due when so many packets of the picture are out
} parity_t;

struct fec_tx {
    bool each; // the pattern for slow streams
    uint16_t seq;
    int count;           // packets of this picture so far
    parity_t column[COLUMNS];
    parity_t ready[READY]; // a ring
    unsigned in, out;
};

fec_tx_t *fec_tx_open(bool each) {
    fec_tx_t *f = calloc(1, sizeof *f);
    if (!f || getrandom(&f->seq, sizeof f->seq, 0) != sizeof f->seq) { free(f); return NULL; }
    f->each = each;
    return f;
}

static void begin(fec_tx_t *f, int column, uint16_t base) {
    parity_t *p = &f->column[column];
    memset(p, 0, sizeof *p);
    put16(p->b + 14, base);
    put16(p->b + 24, (uint32_t)(f->each ? 1 : COLUMNS) << 6);
    p->len = HEAD;
}

// The number of packets a column has so far stands in its own header.
static uint32_t rows(const parity_t *p) { return get16(p->b + 26) >> 6; }

// last: time stamp and SSRC of the last packet, which it carries too.
static void finish(fec_tx_t *f, int column, const uint8_t last[8], int after) {
    if (f->in - f->out == READY) f->out++; // nobody took them
    parity_t *p = &f->ready[f->in++ % READY], *c = &f->column[column];
    memcpy(p->b, c->b, c->len);
    p->len = c->len;
    p->after = after;
    p->b[0] = 0x80;
    p->b[1] = FEC_PT;
    put16(p->b + 2, f->seq++);
    memcpy(p->b + 4, last, 8);
    c->len = 0;
}

void fec_tx_add(fec_tx_t *f, const struct iovec *io, size_t parts) {
    const uint8_t *head = io[0].iov_base;
    int place = f->count++ % (f->each ? 1 : MATRIX), column = place % COLUMNS;
    uint16_t seq = (uint16_t)get16(head + 2);
    if (place == 0) for (int c = 0; c < (f->each ? 1 : COLUMNS); c++) begin(f, c, (uint16_t)(seq + c));
    parity_t *p = &f->column[column];
    size_t len = 0;
    for (size_t i = 0; i < parts; i++) {
        size_t skip = i ? 0 : 12, n = io[i].iov_len - skip;
        if (len + n > SLOT) return; // never: packets are smaller
        mix(p->b + HEAD + len, (const uint8_t *)io[i].iov_base + skip, n);
        len += n;
    }
    p->b[12] ^= head[0] & 0x3f;
    p->b[13] ^= head[1];
    mix(p->b + 16, head + 4, 4);
    uint8_t size[2];
    put16(size, (uint32_t)len);
    mix(p->b + 20, size, 2);
    put16(p->b + 26, (rows(p) + 1) << 6);
    if (HEAD + len > p->len) p->len = HEAD + len;
    memcpy(p->b + 4, head + 4, 8); // no other packet of the matrix is later
    if (f->each) finish(f, 0, head + 4, f->count);
    // The first is due after the fourth packet of the next matrix, the second 16 later.
    else if (place == MATRIX - 1) for (int c = 0; c < COLUMNS; c++) finish(f, c, head + 4, f->count + FIRST + c * ROWS);
}

void fec_tx_end(fec_tx_t *f) {
    int begun = f->each ? 0 : f->count % MATRIX;
    uint8_t last[8];
    memcpy(last, f->column[(begun + 1) % COLUMNS].b + 4, 8);
    for (int c = 0; begun && c < COLUMNS; c++) finish(f, c, last, f->count - begun + MATRIX + FIRST + c * ROWS);
    f->count = 0;
}

int fec_tx_after(const fec_tx_t *f) { return f->in == f->out ? -1 : f->ready[f->out % READY].after; }

int fec_tx_room(const fec_tx_t *f) {
    int next = fec_tx_after(f), room = f->each ? READY : MATRIX + FIRST - f->count % MATRIX;
    return next > f->count && next - f->count < room ? next - f->count : room;
}

struct iovec fec_tx_take(fec_tx_t *f) {
    parity_t *p = &f->ready[f->out++ % READY];
    return (struct iovec){p->b, p->len};
}

void fec_tx_drop(fec_tx_t *f) {
    f->out = f->in;
    f->count = 0;
}

// ---- receiving ----

typedef struct {
    uint8_t b[HEAD + SLOT];
    int len; // 0: empty
    int64_t at;
} held_t;

struct fec_rx {
    int slots, pt;
    bool started;
    uint32_t ssrc, time; // of the newest packet
    uint16_t first;      // the packet it began with
    int fresh;           // so many more until none from before can be named
    struct { uint8_t b[SLOT]; uint16_t len, seq; } *kept;
    held_t held[HELD];
    unsigned next;
};

fec_rx_t *fec_rx_open(int slots, int pt) {
    fec_rx_t *f = calloc(1, sizeof *f);
    if (!f) return NULL;
    f->slots = slots;
    f->pt = pt;
    if (!(f->kept = calloc((size_t)slots, sizeof *f->kept))) { free(f); return NULL; }
    return f;
}

void fec_rx_close(fec_rx_t *f) {
    if (!f) return;
    free(f->kept);
    free(f);
}

void fec_rx_packet(fec_rx_t *f, const uint8_t *b, int len) {
    if (len < 12 || len > SLOT || b[0] >> 6 != 2 || (b[1] & 0x7f) != f->pt) return;
    if (!f->started || get32(b + 8) != f->ssrc) {
        for (int i = 0; i < f->slots; i++) f->kept[i].len = 0;
        for (int i = 0; i < HELD; i++) f->held[i].len = 0;
        f->started = true;
        f->ssrc = get32(b + 8);
        f->first = (uint16_t)get16(b + 2);
        f->fresh = f->slots;
    }
    if (f->fresh) f->fresh--;
    f->time = get32(b + 4);
    uint16_t seq = (uint16_t)get16(b + 2);
    int i = seq % f->slots;
    memcpy(f->kept[i].b, b, (size_t)len);
    f->kept[i].len = (uint16_t)len;
    f->kept[i].seq = seq;
}

void fec_rx_parity(fec_rx_t *f, const uint8_t *b, int len, int64_t now) {
    if (!f->started || len < HEAD || len > HEAD + SLOT || b[0] != 0x80 || b[12] & 0x80 || get32(b + 8) != f->ssrc) return;
    if (f->fresh && (int16_t)(get16(b + 14) - f->first) < 0) return; // what came before the start is not lost
    int offset = (int)(get16(b + 24) >> 6), n = (int)(get16(b + 26) >> 6);
    if (!n || !offset || (n - 1) * offset >= f->slots / 2) return;
    held_t *h = &f->held[f->next++ % HELD];
    memcpy(h->b, b, (size_t)len);
    h->len = len;
    h->at = now;
}

// Works out the packet 'seq' in place, over the header and payload of h. Returns its size, 0: something is wrong.
static int repair(const fec_rx_t *f, held_t *h, uint16_t seq) {
    uint8_t *p = h->b + 16; // where its RTP header has room, right before the payload
    int base = (int)get16(h->b + 14), offset = (int)(get16(h->b + 24) >> 6), n = (int)(get16(h->b + 26) >> 6), room = h->len - HEAD;
    uint8_t sum[10]; // the fields of the header: two bytes, time, size
    memcpy(sum, h->b + 12, 2);
    memcpy(sum + 2, h->b + 16, 6);
    for (int j = 0; j < n; j++) {
        uint16_t s = (uint16_t)(base + j * offset);
        if (s == seq) continue;
        const uint8_t *k = f->kept[s % f->slots].b;
        int len = f->kept[s % f->slots].len - 12;
        if (len > room) return 0;
        uint8_t size[2];
        put16(size, (uint32_t)len);
        mix(sum, k, 2);
        mix(sum + 2, k + 4, 4);
        mix(sum + 6, size, 2);
        mix(h->b + HEAD, k + 12, (size_t)len);
    }
    int len = (int)get16(sum + 6);
    int32_t apart = (int32_t)(get32(sum + 2) - f->time);
    if (len > room || len + 12 > SLOT || (sum[1] & 0x7f) != f->pt || apart > VIDEO_CLOCK || apart < -VIDEO_CLOCK) return 0;
    p[0] = (uint8_t)(0x80 | (sum[0] & 0x3f));
    p[1] = sum[1];
    put16(p + 2, seq);
    memcpy(p + 4, sum + 2, 4);
    put32(p + 8, f->ssrc);
    return len + 12;
}

int fec_rx_repair(fec_rx_t *f, int64_t now, void (*give)(void *ctx, const uint8_t *packet, int len), void *ctx) {
    int repaired = 0;
    for (int i = 0; i < HELD; i++) {
        held_t *h = &f->held[(f->next + (unsigned)i) % HELD]; // the oldest first
        if (!h->len) continue;
        int base = (int)get16(h->b + 14), offset = (int)(get16(h->b + 24) >> 6), n = (int)(get16(h->b + 26) >> 6), missing = 0;
        uint16_t seq = 0;
        for (int j = 0; j < n && missing < 2; j++) {
            uint16_t s = (uint16_t)(base + j * offset);
            if (f->kept[s % f->slots].len && f->kept[s % f->slots].seq == s) continue;
            missing++;
            seq = s;
        }
        if (missing > 1 && now - h->at < MERGE_WAIT) continue; // one of them may still come
        int len = missing == 1 ? repair(f, h, seq) : 0;
        h->len = 0;
        if (!len) continue;
        fec_rx_packet(f, h->b + 16, len);
        give(ctx, h->b + 16, len);
        repaired++;
    }
    return repaired;
}
