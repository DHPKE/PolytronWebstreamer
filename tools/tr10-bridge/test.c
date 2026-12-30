// Checks against the worked examples in the specifications: make test
#include "bridge.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int failed;
#define CHECK(x) do { if (!(x)) { printf("FAILED line %d: %s\n", __LINE__, #x); failed = 1; } } while (0)

// The key is the one of TR-10-13 section 19 (AES-128-CTR); the encrypted
// bytes were worked out with another program.
static const char KEY[] = "650132d60b2700cd2aa3e25f24aa8980 f86c85e76cc45e50 1 2 07 ";
static pep_t *key(char *path, const char *ctr, bool sender) {
    int fd = mkstemp(strcpy(path, "/tmp/tr10-test-XXXXXX"));
    CHECK(fd >= 0 && dprintf(fd, "%s%s\n", KEY, ctr) > 0);
    close(fd);
    return pep_open(path, sender);
}

static void test_pep(void) {
    char path[2][32];
    uint8_t head[32] = {0x80, 96}, data[1500], out[1600], first[1600], b[8];
    pep_t *tx = key(path[0], "0000000000000000", true), *rx = key(path[1], "0000000000000000", false);
    CHECK(tx && rx);
    if (!tx || !rx) return;
    CHECK(pep_block(b, tx) == 8 && get32(b) == 0x00110001 && get32(b + 4) == 0x07010200);
    for (int i = 0; i < 1500; i++) data[i] = (uint8_t)i;
    static const uint8_t want[] = {0x38, 0x9b, 0x91, 0xe2, 0x53, 0xc2, 0xeb, 0xb7, 0x9c, 0x43, 0xae, 0x2c, 0xc6, 0x20, 0x77, 0xfb, 0x14, 0xeb, 0x86, 0x3b};
    size_t n = pep_seal(tx, true, head, 12, data, 20, 0, out);
    CHECK(n == 52 && out[0] == 0x90 && get32(out + 12) == 0xbede0004 && get32(out + 16) == 0x1e000000 && get32(out + 24) == 0 && get32(out + 28) == 0);
    CHECK(!memcmp(out + 32, want, 20));
    CHECK(pep_unseal(rx, out, 12, out + 32, 20, 0) && !memcmp(out + 32, data, 20));
    memcpy(first, out, n);
    // A damaged counter must not spoil what comes after it.
    memset(first + 24, 0xff, 8);
    pep_unseal(rx, first, 12, first + 32, 20, 0);
    n = pep_seal(tx, true, head, 12, data, 20, 0, out);
    CHECK(pep_unseal(rx, out, 12, out + 32, 20, 0) && !memcmp(out + 32, data, 20));
    // A sign of life without content is no loss.
    CHECK(pep_unseal(rx, out, 12, out + 32, 0, 0) && pep_unseal(rx, out, 12, out + 32, 4, 4));
    // The payload header stays as it is, in the head or at the beginning of the data.
    for (size_t in_head = 0; in_head < 8; in_head++)
        for (size_t clear = 0; clear < 8; clear++) {
            memset(head + 12, 0xa5, in_head);
            n = pep_seal(tx, false, head, 12 + in_head, data, 100, clear, out);
            uint8_t plain[128];
            memcpy(plain, head + 12, in_head);
            memcpy(plain + in_head, data, 100);
            CHECK(n == 20 + in_head + 100 && get32(out + 12) == 0xbede0001 && !memcmp(out + 20, plain, clear) && memcmp(out + 20 + clear, plain + clear, 90));
            CHECK(pep_unseal(rx, out, 12, out + 20, in_head + 100, clear) && !memcmp(out + 20, plain, in_head + 100));
        }
    CHECK(!pep_seal(tx, true, head, 12, data, 3, 4, out)); // shorter than its header
    CHECK(pep_seal(tx, true, head, 12, data, 4, 4, out) == 36 && !memcmp(out + 32, data, 4)); // nothing to hide
    uint64_t before = (uint64_t)get32(out + 24) << 32 | get32(out + 28);
    CHECK(pep_unseal(rx, out, 12, out + 32, 4, 4) && pep_seal(tx, true, head, 12, data, 5, 4, out) == 37);
    CHECK(((uint64_t)get32(out + 24) << 32 | get32(out + 28)) == before + 1 && pep_unseal(rx, out, 12, out + 32, 5, 4) && !memcmp(out + 32, data, 5));
    CHECK(!pep_unseal(rx, out, 0, out + 20, 100, 0));      // not encrypted
    // Short counters after a gap mean nothing until a full one comes.
    pep_gap(rx);
    n = pep_seal(tx, false, head, 12, data, 100, 0, out);
    CHECK(n && !pep_unseal(rx, out, 12, out + 20, 100, 0));
    n = pep_seal(tx, true, head, 12, data, 100, 0, out);
    CHECK(n && pep_unseal(rx, out, 12, out + 32, 100, 0) && !memcmp(out + 32, data, 100));
    // Over the end of the short counter, with every tenth packet lost.
    char other[32];
    pep_t *long_tx = key(other, "0000000000fffe00", true), *long_rx = pep_open(other, false);
    CHECK(long_tx && long_rx);
    for (int i = 0; i < 3000; i++) {
        n = pep_seal(long_tx, i % 1000 == 0, head, 12, data, 1200, 0, out);
        int ext = i % 1000 ? 8 : 20;
        if (i % 10 == 3) continue;
        CHECK(n && pep_unseal(long_rx, out, 12, out + 12 + ext, 1200, 0) && !memcmp(out + 12 + ext, data, 1200));
    }
    // A new process goes on behind everything the last one used, and not too far (2^24).
    FILE *f = fopen(other, "r");
    char line[96] = "";
    CHECK(f && fgets(line, sizeof line, f));
    if (f) fclose(f);
    unsigned long long kept = strtoull(line + 57, NULL, 16), used = 0xfffe00 + 3000 * 75;
    CHECK(kept >= used && kept - used <= 1 << 22);
    // Broken header extensions.
    for (int i = 0; i < 200000; i++) {
        for (int k = 12; k < 60; k++) out[k] = (uint8_t)rand();
        put32(out + 12, 0xbede0000 | (uint32_t)(rand() % 12));
        if (i & 1) out[16] = 0x1e;
        pep_unseal(long_rx, out, 12, out + 64, 100, 0);
    }
    uint8_t raw[32] = {0};
    CHECK(pep_clear("raw", raw, 32) == 8 && pep_clear("raw", raw, 7) == 7 && pep_clear("", raw, 9) == 0 && pep_clear("smpte291", raw, 3) == ANC_HEAD);
    raw[6] = 0x80;
    CHECK(pep_clear("raw", raw, 32) == 14 && pep_clear("raw", raw, 10) == 10);
    unlink(path[0]); unlink(path[1]); unlink(other);
}

// ---- two paths ----

static struct {
    int given, lost, restarts, wrong;
    uint32_t last; // number in the last packet
    int64_t t;
} got;

// Every packet holds its number, and those after a new start begin at a million.
static void got_packet(void *ctx, uint8_t *b, int len) {
    (void)ctx;
    uint32_t n = get32(b + 12);
    if (len != 100 || (got.given && n <= got.last) || get16(b + 2) != ((n + 65000) & 0xffff)) got.wrong++;
    got.given++;
    got.last = n;
}
static void got_loss(void *ctx, int n) { (void)ctx; got.lost += n; }
static void got_restart(void *ctx, uint32_t ssrc) { (void)ctx; (void)ssrc; got.restarts++; }

static const int PTS[2] = {96, 98};
static merge_t *merge_new(int slots) {
    memset(&got, 0, sizeof got);
    got.t = 1000 * SEC;
    return merge_open(slots, PTS, (merge_out_t){NULL, got_packet, got_loss, got_restart});
}

static void put(merge_t *m, int path, uint32_t n, uint32_t ssrc) {
    uint8_t b[100] = {0x80, (uint8_t)PTS[path]};
    put16(b + 2, (n + 65000) & 0xffff); // the 16 bits run over soon
    put32(b + 8, ssrc);
    put32(b + 12, n);
    merge_in(m, path, b, sizeof b, got.t);
}

// Sends the packets from..to, one every 'step' ns, on two paths. drop tells
// what a path loses; the second is 'lag' ns behind. Arrivals come in lots.
typedef bool (*drop_t)(int path, uint32_t n);
static void both(merge_t *m, uint32_t from, uint32_t to, int64_t step, int64_t lag, uint32_t ssrc, drop_t drop) {
    int64_t t0 = got.t;
    uint32_t next[2] = {from, from};
    while (next[0] < to || next[1] < to) {
        got.t += 200000;
        for (int k = 0; k < 2; k++)
            for (; next[k] < to && t0 + (int64_t)(next[k] - from) * step + k * lag <= got.t; next[k]++)
                if (!drop || !drop(k, next[k])) put(m, k, next[k], ssrc);
        merge_tick(m, got.t);
    }
    for (int i = 0; i < 100; i++) merge_tick(m, got.t += 200000);
}

static bool drop_apart(int path, uint32_t n) { return path ? n % 50 == 7 : n % 40 == 11; } // never the same: 40a+11 = 50b+7 has no solution
static bool drop_same(int path, uint32_t n) { return n == 5000 || n == 5001 || (path == 0 && n % 100 == 3); }
static bool drop_second(int path, uint32_t n) { return path && n >= 3000 && n < 9000; }
static bool drop_first(int path, uint32_t n) { return !path && n >= 3000 && n < 9000; }
static bool drop_all_second(int path, uint32_t n) { (void)n; return path; }

static void test_merge(void) {
    enum { N = 20000, STEP = 10000 }; // 100,000 packets a second
    struct { const char *name; int64_t lag; drop_t drop; int lost; } runs[] = {
        {"equal", 0, NULL, 0}, {"9 ms apart", 9 * SEC / 1000, NULL, 0}, {"each loses others", 9 * SEC / 1000, drop_apart, 0},
        {"both lose the same", 5 * SEC / 1000, drop_same, 2}, {"second stops and returns", 9 * SEC / 1000, drop_second, 0},
        {"first stops and returns", 9 * SEC / 1000, drop_first, 0}, {"second never comes", 0, drop_all_second, 0},
    };
    for (size_t i = 0; i < sizeof runs / sizeof *runs; i++) {
        merge_t *m = merge_new(4096);
        both(m, 0, N, STEP, runs[i].lag, 7, runs[i].drop);
        if (got.given != N - runs[i].lost || got.lost != runs[i].lost || got.wrong || got.restarts) {
            printf("FAILED %s: given %d, lost %d, wrong %d, restarts %d\n", runs[i].name, got.given, got.lost, got.wrong, got.restarts);
            failed = 1;
        }
        merge_stats_t *s = merge_stats(m);
        if (runs[i].drop == drop_apart) CHECK(s->lost[0] == 500 && s->lost[1] == 400);
        if (!runs[i].drop) CHECK(s->pairs == N && llabs(s->apart / N - runs[i].lag) <= 400000 && !s->late && !s->lost[0] && !s->lost[1]);
        merge_close(m);
    }
    { // a new start of the sender: the slower path still brings old packets
        merge_t *m = merge_new(4096);
        both(m, 0, 3000, STEP, 0, 7, NULL);
        got.t += 60 * SEC / 1000;
        for (uint32_t n = 0; n < 1000; n++) {
            got.t += STEP;
            put(m, 0, 1000000 + n, 8);
            put(m, 1, 2000 + n, 7);
        }
        for (uint32_t n = 0; n < 1000; n++) put(m, 1, 1000000 + n, 8);
        CHECK(got.given == 4000 && got.restarts == 1 && !got.wrong && merge_stats(m)->foreign == 1000);
        // The same sender goes on far ahead, and far behind.
        got.t += 60 * SEC / 1000;
        put(m, 0, 1020000, 8);
        CHECK(got.given == 4001 && got.restarts == 2 && !got.wrong);
        got.t += 60 * SEC / 1000;
        got.given = 0;
        put(m, 1, 1006000, 8);
        CHECK(got.given == 1 && got.restarts == 3);
        got.t += 2 * SEC; // a little behind, after a long silence
        got.given = 0;
        put(m, 1, 1005990, 8);
        CHECK(got.given == 1 && got.restarts == 4);
        // One damaged number changes nothing.
        put(m, 0, 1030000, 8);
        put(m, 1, 1005991, 8);
        CHECK(got.given == 2 && got.restarts == 4 && !merge_waits(m));
        merge_close(m);
    }
    { // both paths miss so much that the numbers seem to come from before
        merge_t *m = merge_new(16384);
        both(m, 0, 20000, STEP, 0, 7, NULL);
        got.t += 220 * SEC / 1000;
        got.given = 0;
        atomic_store(&merge_stats(m)->lost[1], 5000);
        both(m, 20000 + 57000, 20000 + 57000 + 9000, STEP, 0, 7, NULL);
        CHECK(got.given >= 9000 - 20 && got.restarts == 1 && !got.wrong && merge_stats(m)->lost[1] == 5000);
        merge_close(m);
    }
    { // few packets, and the second path far behind: copies stay copies
        merge_t *m = merge_new(256);
        for (uint32_t n = 0; n < 300; n += 30) {
            for (uint32_t i = 0; i < 30; i++) if (i != 5) put(m, 0, n + i, 7);
            merge_tick(m, got.t += 60 * SEC / 1000);
            for (uint32_t i = 0; i < 30; i++) put(m, 1, n + i, 7);
            merge_tick(m, got.t += 140 * SEC / 1000);
        }
        CHECK(got.given == 290 && got.lost == 10 && !got.wrong && !got.restarts);
        merge_close(m);
    }
    { // the program was held up: the missing packet waits in the socket of the other path
        merge_t *m = merge_new(256);
        put(m, 0, 0, 7);
        put(m, 0, 2, 7);
        got.t += 2 * MERGE_WAIT;
        put(m, 0, 3, 7);
        put(m, 1, 1, 7);
        merge_tick(m, got.t);
        CHECK(got.given == 4 && !got.lost);
        merge_close(m);
    }
    { // more packets than fit wait behind a gap: it is given up early
        merge_t *m = merge_new(256);
        put(m, 0, 0, 7);
        for (uint32_t n = 2; n < 600; n++) put(m, 0, n, 7);
        CHECK(got.given == 599 && got.lost == 1 && !got.wrong && !got.restarts);
        put(m, 0, 610, 7); // a gap is given up after 12 ms, not before
        merge_tick(m, got.t + MERGE_WAIT - 1);
        CHECK(got.given == 599);
        merge_tick(m, got.t + MERGE_WAIT);
        CHECK(got.given == 600 && got.lost == 11);
        merge_close(m);
    }
    { // another order on one path
        merge_t *m = merge_new(256);
        put(m, 0, 0, 7);
        for (uint32_t n = 1; n < 1000; n += 3) { put(m, 0, n + 2, 7); put(m, 0, n, 7); put(m, 0, n + 1, 7); }
        CHECK(got.given == 1000 && !got.lost && !got.wrong && !merge_stats(m)->lost[0]);
        merge_close(m);
    }
    { // one waits already when an earlier one comes that still has a gap before it
        merge_t *m = merge_new(256);
        put(m, 0, 0, 7);
        put(m, 0, 5, 7);
        put(m, 1, 3, 7);
        merge_tick(m, got.t + MERGE_WAIT);
        CHECK(got.given == 3 && got.lost == 3 && !got.wrong && !merge_waits(m));
        merge_close(m);
    }
    { // whatever comes, nothing may break
        merge_t *m = merge_new(256);
        for (int i = 0; i < 3000000; i++) {
            uint8_t b[100] = {0x80, (uint8_t)PTS[i & 1]};
            put16(b + 2, (uint32_t)(rand() % 8 ? i / 2 + rand() % 600 : rand()));
            put32(b + 8, rand() % 5000 ? 7 : 8);
            got.t += rand() % 100000 ? rand() % 100000 : 70 * SEC / 1000;
            merge_in(m, i & 1, b, sizeof b, got.t);
        }
        CHECK(got.given > 100000);
        merge_close(m);
    }
}

// ---- error correction ----

enum { PACKETS = 700, PICTURE = 70 }; // two whole matrices and a part of one
static struct { uint8_t b[1500]; int len; bool back; } sent[PACKETS];
static int came_back;

static void repaired(void *ctx, const uint8_t *b, int len) {
    (void)ctx;
    int i = (uint16_t)(get16(b + 2) - 65400);
    CHECK(i < PACKETS && len == sent[i].len && memcmp(b, sent[i].b, (size_t)len) == 0);
    if (i < PACKETS) sent[i].back = true;
    came_back++;
}

static void count_only(void *ctx, const uint8_t *b, int len) { (void)ctx; (void)b; came_back += len >= 12 && len <= 1600; }

static bool lose_none(int i) { (void)i; return false; }
static bool lose_one(int i) { return i % 32 == 9; }
static bool lose_pair(int i) { return i % PICTURE % 32 == 5 || i % PICTURE % 32 == 6; } // in a row
static bool lose_three(int i) { return i >= 110 && i < 113; } // in one matrix
static bool lose_end(int i) { return i % PICTURE == PICTURE - 1; } // the packet with the marker
static bool lose_start(int i) { return i && i % PICTURE == 0; }

static void correction(const char *name, bool each, bool (*lose)(int), int lost, int back) {
    fec_tx_t *t = fec_tx_open(each);
    fec_rx_t *r = fec_rx_open(2048, 96);
    int expected = -1;
    came_back = 0;
    for (int i = 0; i < PACKETS; i++) {
        uint8_t *b = sent[i].b;
        int at = i % PICTURE;
        sent[i].len = at == PICTURE - 1 ? 13 + rand() % 1000 : at % 7 ? 1444 : 12 + rand() % 1400;
        sent[i].back = false;
        for (int k = 12; k < sent[i].len; k++) b[k] = (uint8_t)rand();
        b[0] = at % 5 ? 0x80 : 0x90; // some have a header extension
        b[1] = (uint8_t)(96 | (at == PICTURE - 1 ? 0x80 : 0));
        put16(b + 2, (uint32_t)(65400 + i) & 0xffff); // it runs over in the middle
        put32(b + 4, (uint32_t)(i / PICTURE * 1800));
        put32(b + 8, 77);
        struct iovec io[2] = {{b, 12}, {b + 12, (size_t)sent[i].len - 12}};
        int room = fec_tx_room(t), next = fec_tx_after(t);
        CHECK(room > 0 && (each || (room <= 36 - at % 32 && (next < 0 || at + room <= next))));
        fec_tx_add(t, io, 2);
        if (lose(i)) lost--;
        else fec_rx_packet(r, b, sent[i].len);
        bool last = at == PICTURE - 1;
        if (last) fec_tx_end(t);
        for (int after; (after = fec_tx_after(t)) >= 0 && (last || after <= at + 1);) {
            if (!each && !last) CHECK(after == at + 1 && (after % 32 == 4 || after % 32 == 20)); // on the dot
            struct iovec p = fec_tx_take(t);
            const uint8_t *q = p.iov_base;
            int offset = (int)(get16(q + 24) >> 6), n = (int)(get16(q + 26) >> 6);
            CHECK(p.iov_len <= 1444 + 16 && q[0] == 0x80 && !get16(q + 22) && offset == (each ? 1 : 2) && n == (each ? 1 : after >= 100 ? 3 : 16));
            if (expected >= 0) CHECK((int)get16(q + 2) == expected);
            expected = (int)(get16(q + 2) + 1) & 0xffff;
            CHECK(get32(q + 4) == (uint32_t)(i / PICTURE * 1800) && get32(q + 8) == 77);
            fec_rx_parity(r, q, (int)p.iov_len, i);
        }
        fec_rx_repair(r, i, repaired, NULL);
    }
    if (lost || came_back != back) {
        printf("FAILED correction, %s: %d came back, not %d (%d)\n", name, came_back, back, lost);
        failed = 1;
    }
    for (int i = 0; i < PACKETS && lost + came_back == back && back && lose != lose_three; i++) CHECK(sent[i].back == lose(i));
    free(t);
    fec_rx_close(r);
}

static void test_fec(void) {
    uint8_t held[48];
    for (int each = 0; each < 2; each++) {
        correction("nothing lost", each, lose_none, 0, 0);
        correction("one in 32", each, lose_one, 22, 22);
        correction("two in a row", each, lose_pair, 50, 50);
        correction("three in a row", each, lose_three, 3, each ? 3 : 1); // of the matrix only the one in the middle
        correction("the end of a picture", each, lose_end, 10, 10);
        correction("its start", each, lose_start, 9, 9);
    }
    { // a matrix with one packet: the second column has none, and both are sent
        fec_tx_t *t = fec_tx_open(false);
        uint8_t b[20] = {0x80, 96, 1, 0};
        struct iovec io = {b, sizeof b}, p;
        put32(b + 4, 1234);
        put32(b + 8, 77);
        fec_tx_add(t, &io, 1);
        fec_tx_end(t);
        p = fec_tx_take(t);
        CHECK(p.iov_len == 28 + 8 && get16((uint8_t *)p.iov_base + 14) == 256 && get16((uint8_t *)p.iov_base + 26) == 1 << 6);
        p = fec_tx_take(t);
        CHECK(p.iov_len == 28 && get16((uint8_t *)p.iov_base + 14) == 257 && !get16((uint8_t *)p.iov_base + 26) && get32((uint8_t *)p.iov_base + 4) == 1234 && get32((uint8_t *)p.iov_base + 8) == 77);
        CHECK(fec_tx_after(t) == -1);
        free(t);
    }
    { // neither another sender nor what was before the start counts
        fec_tx_t *t = fec_tx_open(true);
        fec_rx_t *r = fec_rx_open(512, 96);
        came_back = 0;
        for (int i = 0; i < 40; i++) {
            uint8_t b[20] = {0x80, 96};
            struct iovec io = {b, sizeof b}, p;
            put16(b + 2, (uint32_t)i);
            put32(b + 8, i % 4 == 3 ? 78 : 77);
            fec_tx_add(t, &io, 1);
            p = fec_tx_take(t);
            if (i % 4 != 3 && i >= 10 && i != 21) fec_rx_packet(r, b, sizeof b);
            if (i == 10) fec_rx_parity(r, held, 48, 0); // of packet 9, too late
            if (i == 9) memcpy(held, p.iov_base, p.iov_len);
            fec_rx_parity(r, p.iov_base, (int)p.iov_len, 0);
            fec_rx_repair(r, 0, count_only, NULL);
        }
        CHECK(came_back == 1);
        free(t);
        fec_rx_close(r);
    }
    { // whatever comes, nothing may break
        fec_rx_t *r = fec_rx_open(512, 96);
        for (int i = 0; i < 1000000; i++) {
            uint8_t b[1600] = {0x80, 96};
            int len = i % 8 && rand() % 4 ? rand() % 100 : rand() % 1601;
            put16(b + 2, (uint32_t)(i + rand() % 40));
            b[8] = rand() % 100000 == 0;
            if (i % 8) fec_rx_packet(r, b, len);
            else {
                put16(b + 14, (uint32_t)(i - rand() % 40));
                put16(b + 20, (uint32_t)(rand() % 4 ? rand() % 1600 : rand()));
                put16(b + 24, (uint32_t)(rand() % 4 ? 1 + rand() % 3 : rand()) << 6);
                put16(b + 26, (uint32_t)(rand() % 4 ? 1 + rand() % 20 : rand()) << 6);
                fec_rx_parity(r, b, len, i * 100000LL);
                fec_rx_repair(r, i * 100000LL, count_only, NULL);
            }
        }
        CHECK(came_back > 1000);
        fec_rx_close(r);
    }
}

// ---- AES3 ----

static burst_t caught;
static int bursts;
static void catch(const burst_t *t) { caught = *t; bursts++; }
static int frames;
static void catch_frame(int64_t pts, const uint8_t *b, size_t n) { (void)pts; frames += dolby_frame(b, n) == n; }

// An AC-3 frame with 192 kbit/s and a valid check sum at its end.
static void make_ac3(uint8_t *b, unsigned seed) {
    static const uint8_t head[8] = {0x0b, 0x77, 0, 0, 20, 8 << 3 | 1, 0x40, 0};
    uint32_t crc = 0;
    memcpy(b, head, 8);
    for (int i = 8; i < 766; i++) b[i] = (uint8_t)(seed = seed * 1103515245 + 12345, seed >> 16);
    for (int i = 2; i < 766; i++) {
        crc ^= (uint32_t)b[i] << 8;
        for (int k = 0; k < 8; k++) crc = (crc & 0x8000 ? crc << 1 ^ 0x8005 : crc << 1) & 0xffff;
    }
    put16(b + 766, crc);
}

static void test_aes3(void) {
    // The two examples of EBU Tech 3250, and the words as the program of another maker writes them (with these descriptions).
    uint8_t one[24] = {0x3d, 2, 0, 0, 2}, two[24] = {1};
    aes3_crc(one);
    aes3_crc(two);
    CHECK(one[23] == 0x9b && two[23] == 0x32);
    for (int data = 0; data < 2; data++) {
        uint8_t status[24];
        uint32_t h = 0;
        aes3_status(status, data);
        for (uint32_t n = 0; n < 400; n++)
            for (uint32_t k = 0; k < 2; k++) {
                h = (h ^ aes3_word(status, (int)(n % 192), k, data, n * 0x10307 + k * 0x5555)) * 0x9E3779B1;
                h ^= h >> 15;
            }
        CHECK(h == (data ? 0x8d81e0b6 : 0x3fe2fcf6));
    }
    static uint8_t packed[DOLBY_PACKED];
    uint8_t frame[768], back[4000], status[2][24];
    burst_t t;
    make_ac3(frame, 1);
    CHECK(dolby_frame(frame, 8) == 768 && dolby_pack(frame, 768, packed) == 6144 && burst_ac3(&t, frame, 768));
    CHECK(t.words == 388 && t.word[2] == 0x010100 && burst_type(&t) == BURST_AC3 && burst_samples(&t) == 1536);
    CHECK(burst_bytes(&t, back, sizeof back) == 768 && !memcmp(back, frame, 768));
    CHECK(!burst_ac3(&t, frame, 766));
    { // Dolby Digital Plus: two frames of three blocks each, the second with a part for more channels; the length is in bytes
        static uint8_t plus[3 * 256];
        for (int i = 0; i < 3; i++) {
            uint8_t *f = plus + i * 256;
            uint32_t crc = 0;
            memcpy(f, (const uint8_t[]){0x0b, 0x77, (uint8_t)(i == 2 ? 0x40 : 0), 127, 0x24, 16 << 3}, 6);
            for (int k = 2; k < 254; k++) {
                crc ^= (uint32_t)f[k] << 8;
                for (int n = 0; n < 8; n++) crc = (crc & 0x8000 ? crc << 1 ^ 0x8005 : crc << 1) & 0xffff;
            }
            put16(f + 254, crc);
        }
        CHECK(dolby_pack(plus, 768, packed) == 2 * 24576 && !memcmp(packed, "\x72\xf8\x1f\x4e\x15\0\0\1\x77\x0b", 10));
        CHECK(!memcmp(packed + 24576, "\x72\xf8\x1f\x4e\x15\0\0\2\x77\x0b", 10) && !dolby_pack(plus, 256, packed));
    }
    frame[400] ^= 1;
    CHECK(!dolby_pack(frame, 768, packed) && !dolby_pack(frame, 767, packed));
    frame[400] ^= 1;

    // Sound, then Dolby, then sound: nothing of a burst counts as sound, also without the mark in the description.
    aes3_status(status[0], false);
    aes3_status(status[1], true);
    for (int marked = 0; marked < 2; marked++) {
        static aes3_t a;
        a.burst = catch;
        aes3_reset(&a);
        bursts = 0;
        int plain = 0, wrong = 0, back_at = 0, lost = 0;
        for (int n = 0; n < 80000; n++) {
            bool dolby = n >= 20000 && n < 50720;
            int k = (n - 20000) % 1536 * 2;
            uint32_t w[2] = {(uint32_t)n * 77777, (uint32_t)n * 33333};
            if (dolby) for (int c = 0; c < 2; c++) w[c] = k + c < t.words ? t.word[k + c] : 0;
            if (n == 29300) { aes3_lost(&a); lost = 480; }
            if (lost) { lost--; continue; }
            bool ok = aes3_take(&a, aes3_word(status[dolby && marked], n % 192, false, dolby, w[0]), aes3_word(status[dolby && marked], n % 192, true, dolby, w[1]), n);
            plain += ok;
            wrong += ok && dolby;
            if (n > 50720 && ok && !back_at) back_at = n;
        }
        CHECK(!wrong && plain > 34000 && plain < 35000 && back_at > 50720 && back_at < 50720 + 8192);
        CHECK(bursts == 19 && caught.at == 20000 + 19 * 1536 && caught.words == t.words && !memcmp(caught.word, t.word, (size_t)t.words * 4)); // one was hit
    }
    { // 20 and 24 bits
        static const uint32_t sync[2][2] = {{0x6F8720, 0x54E1F0}, {0x96F872, 0xA54E1F}};
        for (int m = 0; m < 2; m++) {
            int bits = 20 + 4 * m, count = 4 + (768 * 8 + bits - 1) / bits;
            static burst_t u;
            u = (burst_t){.words = count, .word = {sync[m][0], sync[m][1], 1 << 8, 768 * 8 << (24 - bits)}};
            for (int i = 0; i < 768 * 8; i++) u.word[4 + i / bits] |= (uint32_t)(frame[i / 8] >> (7 - i % 8) & 1) << (23 - i % bits);
            static aes3_t a;
            a.burst = catch;
            aes3_reset(&a);
            caught.words = 0;
            for (int i = 0; i < count; i += 2) aes3_take(&a, u.word[i], i + 1 < count ? u.word[i + 1] : 0, i);
            CHECK(caught.words == count && burst_bytes(&caught, back, sizeof back) == 768 && !memcmp(back, frame, 768));
        }
    }
    // Anything may arrive.
    static aes3_t a;
    static ts_t s;
    a.burst = catch;
    aes3_reset(&a);
    static uint8_t big[BURST_WORDS * 3];
    for (int i = 0; i < 3000000; i++) {
        uint32_t w[2] = {(uint32_t)rand() * 3u, (uint32_t)rand() * 3u};
        if (rand() % 200 == 0) { w[0] = t.word[0]; w[1] = t.word[1]; }
        if (rand() % 5000 == 0) aes3_lost(&a);
        int before = bursts;
        aes3_take(&a, w[0], w[1], i);
        if (bursts != before) dolby_pack(big, burst_bytes(&caught, big, sizeof big), packed);
    }
    for (int i = 0; i < 400000; i++) {
        uint8_t p[188] = {0x47, (uint8_t)(rand() % 3 ? 1 : 0x41), 0, (uint8_t)(rand() % 4 ? 0x10 : 0x30)};
        for (int k = 4; k < 188; k++) p[k] = (uint8_t)rand();
        if (p[3] == 0x10 && p[1] & 0x40) {
            memcpy(p + 4, "\0\0\1\xbd", 4);
            p[12] = (uint8_t)(rand() % 40);
            if (p[12] < 100) memcpy(p + 13 + p[12], frame, 8);
        }
        ts_take(&s, p, catch_frame);
    }
    CHECK(frames > 100);
}

// ---- ancillary data ----

static uint8_t ancs[8][ANC_MOST];
static int anc_len[8], anc_count;
static void catch_anc(const uint8_t *b, int len) {
    if (anc_count < 8 && len <= ANC_MOST) memcpy(ancs[anc_count], b, (size_t)len), anc_len[anc_count] = len;
    anc_count++;
}

// Writes a packet the way SMPTE ST 291-1 and RFC 8331 describe it, bit by bit.
static int make_anc(uint8_t *b, uint32_t place, int did, int sdid, const uint8_t *data, int n) {
    int size = 4 + (10 * (n + 4) + 31) / 32 * 4, bit = 32, sum = 0;
    memset(b, 0, (size_t)size);
    put32(b, place);
    for (int i = 0; i < n + 4; i++) {
        int x = i == 0 ? did : i == 1 ? sdid : i == 2 ? n : i < n + 3 ? data[i - 3] : sum & 0x1ff;
        if (i < n + 3) x |= __builtin_parity((unsigned)x) << 8;
        x |= (~x & 0x100) << 1;
        sum += x & 0x1ff;
        for (int k = 9; k >= 0; k--, bit++) b[bit / 8] |= (uint8_t)((x >> k & 1) << (7 - bit % 8));
    }
    return size;
}

static void test_anc(void) {
    static const struct { int did, sdid, n; bool pass; } of[] = {
        {0x61, 1, 73, true}, {0x43, 2, 255, true}, {0x41, 5, 8, true}, {0x60, 0x60, 16, true}, {0x5f, 0xdf, 0, true}, {0x41, 1, 4, false},
        {0xe7, 1, 24, false}, {0xe0, 1, 11, false}, {0xa7, 1, 24, false}, {0xa0, 1, 11, false}, {0xff, 1, 100, false}, {0xef, 1, 18, false}, {0xf4, 0, 16, false}, {0x80, 0, 9, false}};
    uint8_t data[255], b[1600];
    for (int i = 0; i < 255; i++) data[i] = (uint8_t)(i * 37 + 5);
    for (size_t i = 0; i < sizeof of / sizeof *of; i++) { // one alone, with the place it had
        uint8_t want[ANC_MOST];
        int n = make_anc(b + ANC_HEAD, 0x80a01f82, of[i].did, of[i].sdid, data, of[i].n);
        make_anc(want, 0xffffff00, of[i].did, of[i].sdid, data, of[i].n);
        anc_head(b, 7, 1, (size_t)n);
        CHECK(get16(b) == 7 && get16(b + 2) == (uint32_t)n && get32(b + 4) == 1u << 24);
        for (int field = 0; field < 4; field++) {
            b[5] = (uint8_t)(field << 6);
            anc_count = 0;
            bool pass = of[i].pass && field != 1;
            CHECK(anc_take(b, ANC_HEAD + n, catch_anc) == pass && anc_count == pass);
            CHECK(!pass || (anc_len[0] == n && !memcmp(ancs[0], want, (size_t)n) && anc_shape(ancs[0]) == (of[i].did == 0x41)));
        }
        b[5] = 0;
        for (int cut = 0; cut < ANC_HEAD + n; cut++) CHECK(anc_take(b, cut, catch_anc) == 0); // cut off
        put16(b + 2, (uint32_t)n - 4); // the length says less
        CHECK(anc_take(b, ANC_HEAD + n, catch_anc) == 0);
        put16(b + 2, (uint32_t)n);
        b[ANC_HEAD + 5] ^= 0x10; // damaged
        CHECK(anc_take(b, ANC_HEAD + n, catch_anc) == 0);
    }
    // Several, with a damaged one and an unwanted one between them, and more announced than there are.
    int len = make_anc(b + ANC_HEAD, 0x7fffff00, 0x61, 1, data, 20), second = len;
    len += make_anc(b + ANC_HEAD + len, 0x7fffff00, 0x61, 2, data, 21);
    int third = len;
    len += make_anc(b + ANC_HEAD + len, 0x7fffff00, 0xe6, 1, data, 22);
    len += make_anc(b + ANC_HEAD + len, 0x7fffff00, 0x43, 2, data, 23);
    anc_head(b, 0, 9, (size_t)len);
    b[ANC_HEAD + second + 12] ^= 1;
    anc_count = 0;
    CHECK(anc_take(b, (int)sizeof b, catch_anc) == 2 && anc_len[0] == second && anc_len[1] == len - third - (4 + (10 * 26 + 31) / 32 * 4));
    CHECK(ancs[0][0] == 0x7f);
    anc_head(b, 0, 0, 0);
    CHECK(anc_take(b, ANC_HEAD, catch_anc) == 0);
    srand(3); // whatever comes: the sanitizers watch
    for (int i = 0; i < 300000; i++) {
        int n = rand() % 200;
        uint8_t *exact = malloc((size_t)n + 1);
        for (int k = 0; k < n; k++) exact[k] = (uint8_t)rand();
        if (n > 4) put16(exact + 2, (uint32_t)(rand() % 200));
        if (n > 4) exact[4] = (uint8_t)(rand() % 6);
        anc_take(exact, n, catch_anc);
        free(exact);
    }
}

// The file with the addresses of the sent streams.
static void test_places(void) {
    const char *file = "/tmp/tr10-test-places";
    struct { const char *text; bool ok; } t[] = {
        {"video 7 on 239.1.1.1:5004 239.1.1.2:5006 /a b/out-1\naudio 0 off - - -\n", true},
        {"", true},
        {"video 7 on - - -\n", false}, // on, but nowhere
        {"video 7 maybe 239.1.1.1:5004 - -\n", false},
        {"video 7 on 239.1.1.1:80 - -\n", false},
        {"smell 7 on 239.1.1.1:5004 - -\n", false},
        {"video 7 on 239.1.1.1:5004\n", false},
    };
    target_t p[KINDS];
    struct stat known = {0};
    for (size_t i = 0; i < sizeof t / sizeof *t; i++) {
        FILE *f = fopen(file, "w");
        CHECK(f && fputs(t[i].text, f) >= 0 && fclose(f) == 0);
        CHECK(read_places(file, p) == t[i].ok);
        if (i) continue;
        CHECK(p[VIDEO].given && p[VIDEO].on && p[VIDEO].number == 7 && !strcmp(p[VIDEO].key, "/a b/out-1"));
        CHECK(p[VIDEO].to[1].sin_port == htons(5006) && p[AUDIO].given && !p[AUDIO].on && !*p[AUDIO].key && !p[DATA].given);
        CHECK(file_changed(file, &known) && !file_changed(file, &known));
    }
    unlink(file);
    CHECK(!read_places(file, p) && !file_changed(file, &known));
}

int main(void) {
    test_aes3();
    test_anc();
    uint8_t b[512], m[128];
    // TR-10-3 section 12
    audio_t a = {.bits = 24, .channels = 8, .ptime_us = 125, .order = "SMPTE2110.(U08)"};
    size_t n = audio_block(m, &a);
    CHECK(n == 36 && get16(m) == 2 && get16(m + 2) == 8 && get32(m + 4) == 48000 && m[8] == 24 && m[9] == 8 && get16(m + 10) == 125);
    CHECK(get32(m + 16) == 4 && memcmp(m + 20, "SMPTE2110.(U08)\0", 16) == 0);
    info_clock("localmac=00-20-FC-32-2F-40", "sender");
    n = build_report(b, 2345, 1666377592 * SEC + 777737730, 4070650991u, 9000560, 432026880, m, n, 0, NULL);
    CHECK(n == 148 && b[0] == 0x80 && b[1] == 200 && get16(b + 2) == 36 && get32(b + 4) == 2345);
    CHECK(get32(b + 8) == 1666377592 && get32(b + 12) == 777737730 && get32(b + 16) == 4070650991u);
    CHECK(get32(b + 20) == 9000560 && get32(b + 24) == 432026880 && get16(b + 28) == 0x5831 && get16(b + 30) == 29);
    CHECK(strcmp((char *)b + 36, "localmac=00-20-FC-32-2F-40") == 0 && strcmp((char *)b + 100, "sender") == 0 && get16(b + 112) == 2);
    uint32_t ssrc, rtp;
    int64_t tai;
    CHECK(parse_report(b, n, &ssrc, &tai, &rtp) && ssrc == 2345 && tai == 1666377592 * SEC + 777737730 && rtp == 4070650991u);
    CHECK(!parse_report(b, 27, &ssrc, &tai, &rtp));
    { // a block about protection behind the one about the sound, whole and cut off
        uint8_t both[64], r[512];
        memcpy(both, m, 36);
        for (uint32_t type = 0x0f; type <= 0x12; type++) {
            put32(both + 36, type << 16 | 1);
            put32(both + 40, 0);
            size_t len = build_report(r, 1, 0, 0, 0, 0, both, 44, 0, "abc");
            const char *p = protection(r, len, false);
            CHECK((p != NULL) == (type == 0x10 || type == 0x11));
            for (size_t cut = 0; cut < len; cut++) CHECK(!protection(r, cut, false) || cut >= 152);
            put16(r + 114, 0xffff);
            CHECK(!protection(r, len, false));
        }
    }
    size_t with = build_report(b, 1, 0, 0, 0, 0, m, 36, 0, "abc");
    CHECK(with == 148 + 16 && b[148] == 0x81 && b[149] == 202 && get16(b + 150) == 3 && b[156] == 1 && b[157] == 3 && b[161] == 0);

    // TR-10-2 section 11; without a cable as source, so the pixel clock counts visible pixels only
    video_t v = {.codec = "raw", .w = 1920, .h = 1080, .rn = 60000, .rd = 1001, .depth = 10,
                 .sampling = "YCbCr-4:2:2", .colorimetry = "BT709", .tcs = "SDR", .range = "NARROW"};
    n = video_block(m, &v, 0, 0);
    CHECK(n == 92 && get16(m) == 1 && get16(m + 2) == 22 && strcmp((char *)m + 4, "YCbCr-4:2:2") == 0);
    CHECK(m[20] == 10 && m[21] == 0x80 && m[22] == 1 && m[23] == 1 && strcmp((char *)m + 24, "NARROW") == 0);
    CHECK(strcmp((char *)m + 36, "BT709") == 0 && strcmp((char *)m + 56, "SDR") == 0 && get16(m + 72) == 1920 && get16(m + 74) == 1080);
    CHECK(get32(m + 76) >> 10 == 60000 && (get32(m + 76) & 1023) == 1001 && get32(m + 84) == 124291708);
    n = build_report(b, 3254, 0, 0, 0, 0, m, n, 0, NULL);
    CHECK(n == 204 && get16(b + 2) == 50 && get16(b + 30) == 43);

    // TR-10-15 part 1, section 9.1
    strcpy(v.codec, "jxs");
    n = video_block(m, &v, 0x4a40, 0x1004);
    static const uint8_t want[12] = {0, 8, 0, 2, 0x80, 0, 0x4a, 0x40, 0x10, 0x04, 0, 0};
    CHECK(n == 104 && get16(m) == 3 && memcmp(m + 92, want, 12) == 0);

    size_t len;
    CHECK(jxs_boxes(b, &v, 1036800, 0x4a40, 0x1008) == 60 && get32(b) == 42 && get32(b + 42) == 18);
    CHECK(get32(b + 16) == 498 && get32(b + 20) == 0x0200003c && get16(b + 24) == 0x8090);
    b[60] = 0xff; b[61] = 0x10; memset(b + 62, 0, 20);
    CHECK(jxs_codestream(b, 80, &len) == b + 60 && len == 20);
    put32(b, 0xfffffff0);
    CHECK(jxs_codestream(b, 80, &len) == NULL);
    CHECK(muldiv(-1, 1, 2) == -1 && muldiv(1700000000 * SEC, 90000, SEC) == 153000000000000);

    if (pep_available()) test_pep();
    test_merge();
    test_places();
    test_fec();

    { // the colour formats FFmpeg delivers
        video_t c = {.input = "yuv422p", .w = 4, .h = 2};
        uint8_t in[16];
        uint16_t y[8], cb[4], cr[4];
        for (int i = 0; i < 16; i++) in[i] = (uint8_t)(10 * i);
        to_422p10(in, &c, y, cb, cr);
        CHECK(input_size(&c) == 16 && y[7] == 280 && cb[0] == 320 && cb[3] == 440 && cr[0] == 480 && cr[3] == 600);
        strcpy(c.input, "yuv420p"); // two colour lines share one here
        to_422p10(in, &c, y, cb, cr);
        CHECK(input_size(&c) == 12 && y[7] == 280 && cb[0] == 320 && cb[3] == 360 && cr[0] == 400 && cr[3] == 440);
    }

    if (jxs_available()) { // a picture there and back
        v = (video_t){.codec = "jxs", .input = "yuv420p", .w = 640, .h = 360, .rn = 25, .rd = 1, .depth = 10, .bpp = 4, .sampling = "YCbCr-4:2:2"};
        for (int rgb = 0; rgb < 2; rgb++) {
            if (rgb) { v.depth = 8; strcpy(v.sampling, "RGB"); strcpy(v.input, "gbrp"); }
            size_t in = input_size(&v), bytes;
            uint8_t *p = malloc(in), *c = malloc(1 << 20), *o = malloc(640 * 360 * 4);
            for (size_t i = 0; i < in; i++) p[i] = (uint8_t)(16 + i % 640 * 200 / 640);
            uint16_t ppih, plev;
            jxs_encoder *e = jxs_encoder_open(&v, 2);
            CHECK(e != NULL);
            jxs_encoder_info(e, &bytes, &ppih, &plev);
            CHECK(ppih == 0x4a40);
            n = jxs_encode(e, p, c, 1 << 20);
            CHECK(n == bytes && n == 640 * 360 / 2);
            jxs_info i;
            CHECK(jxs_look(c, n, &i) && i.w == 640 && i.h == 360 && i.depth == v.depth && !strcmp(i.format, rgb ? "444" : "422"));
            jxs_decoder *d = jxs_decoder_open(c, n, 2);
            CHECK(d && jxs_decode(d, c, n, o, 0, 1));
            int worst = 0;
            for (size_t k = 0; k < 640 * 360 * (rgb ? 3 : 1); k++) {
                int x = rgb ? o[k] : ((uint16_t *)(void *)o)[k] >> 2, y = p[k];
                if (abs(x - y) > worst) worst = abs(x - y);
            }
            printf("%s: Ppih %04x Plev %04x, %zu bytes, largest difference %d\n", rgb ? "RGB" : "4:2:2", ppih, plev, n, worst);
            CHECK(worst <= 6);
        }
    }
    { // TR-10-15 part 3 section 16.1 and part 2 section 16.1
        strcpy(v.codec, "h264");
        CHECK(video_block(m, &v, 0, 0) == 92 && get16(m) == 5);
        coded_info c = {.profile_level = {0x7a, 0, 0x28}};
        static const uint8_t w4[12] = {0, 10, 0, 6, 0, 0, 0, 3, 0x7a, 0, 0x28, 1};
        CHECK(coded_block(m, &v, &c) == 28 && memcmp(m, w4, 12) == 0 && get32(m + 24) == 0);
        strcpy(v.codec, "h265");
        c = (coded_info){.profile = 4, .level = 90, .compatible = {0, 0, 0, 0x10}, .constraints = {0xbd, 8}};
        static const uint8_t w5[28] = {0, 9, 0, 10, 0, 0, 0, 0xbf, 0, 4, 90, 0, 0, 0, 0, 0x10, 0xbd, 8, 0, 0, 0, 0, 0, 0, 'S', 'R', 'S', 'T'};
        CHECK(coded_block(m, &v, &c) == 44 && memcmp(m, w5, 28) == 0 && get32(m + 40) == 0);
    }
    for (int h265 = 0; h265 < 2; h265++) { // into packets, joined again, and into MPEG-TS
        strcpy(v.codec, h265 ? "h265" : "h264");
        static uint8_t unit[70000], out[70000], ts[80000];
        static packet_t p[64];
        size_t sizes[] = {20, 1440, 1441, 60000}, len = 0;
        for (int i = 0; i < 4; i++) {
            put32(unit + len, (uint32_t)sizes[i]);
            for (size_t k = 0; k < sizes[i]; k++) unit[len + 4 + k] = (uint8_t)(k * 7 + (size_t)i);
            int type = i ? h265 ? 19 : 5 : h265 ? 33 : 7;
            unit[len + 4] = (uint8_t)(h265 ? type << 1 : 0x60 | type);
            unit[len + 5] = 1;
            len += 4 + sizes[i];
        }
        int count = cut_coded(&v, unit, len, p, 64);
        joined_t j = {.data = out, .cap = sizeof out};
        CHECK(count == 1 + 1 + 2 + 42 && cut_coded(&v, unit, len, p, 40) == 0);
        cut_coded(&v, unit, len, p, 64);
        for (int i = 0; i < count; i++) {
            uint8_t b[1600];
            size_t h = p[i].head_len - 12u;
            memcpy(b, p[i].head + 12, h);
            memcpy(b + h, unit + p[i].at, p[i].len);
            CHECK(h + p[i].len <= 1440 && join_coded(&v, &j, b, h + p[i].len));
        }
        for (size_t at = 0; at < len; at += 4 + get32(unit + at)) CHECK(get32(out + at) == 1 && memcmp(out + at + 4, unit + at + 4, get32(unit + at)) == 0);
        CHECK(j.len == len && j.sps && j.key && !j.open);
        coded_info c;
        CHECK(coded_look(&v, unit, len, &c));
        for (size_t left = 0; left < 400; left++) { // every way the last packet can be filled
            size_t k = put_ts(ts, h265, out, left, 900000), got = 0;
            CHECK(k % 188 == 0 && k <= ts_size(left));
            for (size_t at = 376; at < k; at += 188) {
                CHECK(ts[at] == 0x47);
                size_t skip = 4 + (ts[at + 3] & 0x20 ? 1u + ts[at + 4] : 0) + (at == 376 ? 14 : 0);
                CHECK(skip <= 188 && memcmp(ts + at + skip, out + got, 188 - skip) == 0);
                got += 188 - skip;
            }
            CHECK(got == left);
        }
    }
    { // the sound map, replaced while it is used
        const char *file = "/tmp/tr10-test-map", *next = "/tmp/tr10-test-map.new";
        int from[2];
        sound_map(1, from);
        CHECK(from[0] == 0 && from[1] == -1); // without one
        static const struct { const char *text; int channels, left, right; } of[] = {
            {"8 3\n", 8, 7, 2}, {"8 3\n", 4, -1, 2}, {"0 1\n", 2, -1, 0}, {"nothing", 2, -1, 0}, {"65 1\n", 2, -1, 0}, {"2", 2, -1, 0}, {"2 1\n", 2, 1, 0}};
        unlink(file);
        for (size_t i = 0; i < sizeof of / sizeof *of; i++) {
            FILE *f = fopen(next, "w");
            CHECK(f && fputs(of[i].text, f) >= 0 && fclose(f) == 0 && rename(next, file) == 0);
            if (!i) CHECK(sound_map_open(file));
            usleep(100000);
            sound_map(of[i].channels, from);
            CHECK(from[0] == of[i].left && from[1] == of[i].right);
        }
        unlink(file);
        usleep(50000);
        sound_map(2, from);
        CHECK(from[0] == 1 && from[1] == 0); // what was valid stays
    }
    printf(failed ? "FAILED\n" : "ok\n");
    return failed;
}
