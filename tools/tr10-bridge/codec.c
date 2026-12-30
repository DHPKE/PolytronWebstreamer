// H.264 and H.265 pictures: cutting them into RTP packets and joining them
// again (RFC 6184, RFC 7798), what TR-10-15 part 2 and 3 want to know about
// them, FLV from the encoder and MPEG-TS to FFmpeg.
//
// Inside this program an access unit (a coded picture) is a row of NAL units,
// each after its length in four bytes.
#include "bridge.h"
#include <stdlib.h>
#include <string.h>

// Payload of a packet: with RTP and UDP headers at most 1,460 bytes (ST 2110-10). See also run_send.
size_t coded_room = 1440;

bool is_coded(const video_t *v) { return v->codec[0] == 'h'; }
static bool is_265(const video_t *v) { return strcmp(v->codec, "h265") == 0; }
static int nal_type(bool h265, const uint8_t *nal) { return h265 ? nal[0] >> 1 & 63 : nal[0] & 31; }
static bool is_sps(bool h265, int type) { return type == (h265 ? 33 : 7); }

// The next NAL unit from *at on; false at the end or when a length is wrong.
static bool next_nal(const uint8_t *unit, size_t len, size_t *at, const uint8_t **nal, size_t *n) {
    if (len - *at < 4) return false;
    *n = get32(unit + *at);
    *nal = unit + *at + 4;
    if (*n > len - *at - 4) return false;
    *at += 4 + *n;
    return true;
}

// ---- sending ----

// Cuts an access unit into packets, without the RTP header. Returns their number, 0 when there are more than max.
int cut_coded(const video_t *v, const uint8_t *unit, size_t len, packet_t *p, int max) {
    bool h265 = is_265(v);
    size_t head = h265 ? 2 : 1, at = 0, n;
    const uint8_t *nal;
    int count = 0;
    while (next_nal(unit, len, &at, &nal, &n)) {
        if (n <= head) continue;
        uint32_t from = (uint32_t)(nal - unit);
        if (n <= coded_room) {
            if (count == max) return 0;
            p[count].head_len = 12;
            p[count].at = from;
            p[count++].len = (uint16_t)n;
            continue;
        }
        size_t room = coded_room - head - 1;
        for (size_t done = head; done < n;) { // fragments (FU-A, FU)
            if (count == max) return 0;
            packet_t *q = &p[count++];
            size_t take = n - done < room ? n - done : room;
            uint8_t flags = (uint8_t)((done == head ? 0x80 : 0) | (done + take == n ? 0x40 : 0) | nal_type(h265, nal));
            uint8_t *h = q->head + 12;
            if (h265) {
                h[0] = (uint8_t)((nal[0] & 0x81) | 49 << 1);
                h[1] = nal[1];
                h[2] = flags;
            } else {
                h[0] = (uint8_t)((nal[0] & 0xe0) | 28);
                h[1] = flags;
            }
            q->head_len = (uint8_t)(12 + head + 1);
            q->at = from + (uint32_t)done;
            q->len = (uint16_t)take;
            done += take;
        }
    }
    return count;
}

// Reads the values the SDP and the info block name from the sequence
// parameter set of an access unit. False when it has none.
bool coded_look(const video_t *v, const uint8_t *unit, size_t len, coded_info *c) {
    bool h265 = is_265(v);
    size_t at = 0, n;
    const uint8_t *nal;
    while (next_nal(unit, len, &at, &nal, &n)) {
        if (n < 4 || !is_sps(h265, nal_type(h265, nal))) continue;
        uint8_t b[16];
        size_t k = 0;
        for (size_t i = h265 ? 3 : 1, zeros = 0; i < n && k < sizeof b; i++) { // without the emulation prevention bytes
            if (zeros >= 2 && nal[i] == 3) { zeros = 0; continue; }
            zeros = nal[i] ? 0 : zeros + 1;
            b[k++] = nal[i];
        }
        if (k < (h265 ? 12 : 3)) continue;
        memset(c, 0, sizeof *c);
        if (h265) {
            c->space = b[0] >> 6;
            c->tier = b[0] >> 5 & 1;
            c->profile = b[0] & 31;
            memcpy(c->compatible, b + 1, 4);
            memcpy(c->constraints, b + 5, 6);
            c->level = b[11];
        } else memcpy(c->profile_level, b, 3);
        return true;
    }
    return false;
}

// TR-10-15 part 3 section 16 (H.264) and part 2 (H.265). The parameter sets are in the stream only.
size_t coded_block(uint8_t *b, const video_t *v, const coded_info *c) {
    if (!is_265(v)) {
        memset(b, 0, 28);
        put16(b, 0x000a);
        put16(b + 2, 6);
        put32(b + 4, 3); // profile-level-id, packetization-mode
        memcpy(b + 8, c->profile_level, 3);
        b[11] = 1;
        return 28;
    }
    memset(b, 0, 44);
    put16(b, 0x0009);
    put16(b + 2, 10);
    put32(b + 4, 0xbf); // the first six and tx-mode
    b[8] = c->space;
    b[9] = c->profile;
    b[10] = c->level;
    b[11] = c->tier;
    memcpy(b + 12, c->compatible, 4);
    memcpy(b + 16, c->constraints, 6);
    memcpy(b + 24, "SRST", 4);
    return 44;
}

// Reads the next access unit from an encoder that writes FLV: the one simple
// format of FFmpeg that says how long a picture is, so it can leave at once.
// Returns its length, 0 at the end. *out grows as needed.
size_t read_flv(int fd, uint8_t **out, size_t *cap, bool *key) {
    static bool begun;
    uint8_t h[24];
    if (!begun && (!read_full(fd, h, 13) || memcmp(h, "FLV", 3))) return 0;
    begun = true;
    for (;;) {
        if (!read_full(fd, h, 11)) return 0;
        size_t n = (size_t)h[1] << 16 | get16(h + 2), head = 5;
        bool video = (h[0] & 31) == 9;
        if (n + 4 > *cap) {
            uint8_t *more = realloc(*out, n + 4);
            if (!more) return 0;
            *out = more;
            *cap = n + 4;
        }
        uint8_t *b = *out;
        if (!read_full(fd, b, n + 4)) return 0; // with the length of the tag behind it
        if (!video || n <= 5) continue;
        *key = (b[0] >> 4 & 7) == 1;
        if (b[0] & 0x80) { // the newer kind for H.265: with a name of the codec
            int type = b[0] & 15;
            if (type != 1 && type != 3) continue;
            if (type == 1) head = 8;
        } else if (b[1] != 1) continue;
        if (n <= head) continue;
        memmove(b, b + head, n - head);
        return n - head;
    }
}

// ---- receiving ----

static const uint8_t start_code[4] = {0, 0, 0, 1};

static bool append(joined_t *j, const uint8_t *b, size_t n) {
    if (n > j->cap - j->len) return false;
    memcpy(j->data + j->len, b, n);
    j->len += n;
    return true;
}

static bool begin_nal(joined_t *j, bool h265, const uint8_t *nal, size_t n) {
    int type = nal_type(h265, nal);
    if (is_sps(h265, type)) j->sps = true;
    if (h265 ? type >= 16 && type <= 21 : type == 5) j->key = true;
    return append(j, start_code, 4) && append(j, nal, n);
}

// Adds what a packet carries to a picture, with start codes. False: the picture is damaged.
bool join_coded(const video_t *v, joined_t *j, const uint8_t *b, size_t n) {
    bool h265 = is_265(v);
    size_t head = h265 ? 2 : 1;
    if (n <= head) return n == 0; // an empty packet is only a sign of life
    int type = nal_type(h265, b);
    if (type == (h265 ? 48 : 24)) { // several NAL units in one packet
        for (size_t at = head; at + 2 <= n;) {
            size_t part = get16(b + at);
            at += 2;
            if (part < head || part > n - at || !begin_nal(j, h265, b + at, part)) return false;
            at += part;
        }
        return !j->open;
    }
    if (type == (h265 ? 49 : 28)) { // a part of one
        if (n < head + 2) return false;
        uint8_t flags = b[head], nal[2] = {(uint8_t)((b[0] & 0xe0) | (flags & 31)), 0};
        if (h265) {
            nal[0] = (uint8_t)((b[0] & 0x81) | (flags & 63) << 1);
            nal[1] = b[1];
        }
        bool first = flags & 0x80;
        if (first == j->open) return false; // the beginning or the end of one is missing
        if (first && !begin_nal(j, h265, nal, head)) return false;
        j->open = !(flags & 0x40);
        return append(j, b + head + 1, n - head - 1);
    }
    if (j->open || (type == 0 && !h265) || type > (h265 ? 47 : 23)) return false; // interleaved packets are not part of TR-10
    return begin_nal(j, h265, b, n);
}

// ---- MPEG-TS, the way FFmpeg gets coded pictures with their time ----

static uint32_t crc_mpeg(const uint8_t *b, size_t n) {
    uint32_t c = 0xffffffff;
    while (n--) {
        c ^= (uint32_t)*b++ << 24;
        for (int i = 0; i < 8; i++) c = c << 1 ^ (c >> 31 ? 0x04c11db7 : 0);
    }
    return c;
}

enum { PMT_PID = 0x1000, PICTURE_PID = 0x100 };

static uint8_t *put_table(uint8_t *o, int pid, uint8_t counter, const uint8_t *table, size_t n) {
    memset(o, 0xff, 188);
    o[0] = 0x47;
    put16(o + 1, 0x4000u | (uint32_t)pid);
    o[3] = (uint8_t)(0x10 | (counter & 15));
    o[4] = 0;
    memcpy(o + 5, table, n);
    put32(o + 5 + n, crc_mpeg(table, n));
    return o + 188;
}

// The most bytes put_ts makes of a picture.
size_t ts_size(size_t len) { return ((len + 14) / 184 + 5) * 188; }

// Packs a picture that belongs to a time (90 kHz) into MPEG-TS.
size_t put_ts(uint8_t *out, bool h265, const uint8_t *data, size_t len, uint64_t pts) {
    static uint8_t tables, pictures;
    uint8_t *o = out;
    static const uint8_t pat[] = {0, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe0 | PMT_PID >> 8, PMT_PID & 255};
    uint8_t type = h265 ? 0x24 : 0x1b;
    uint8_t pmt[] = {2, 0xb0, 18, 0, 1, 0xc1, 0, 0, 0xe0 | PICTURE_PID >> 8, PICTURE_PID & 255, 0xf0, 0, type, 0xe0 | PICTURE_PID >> 8, PICTURE_PID & 255, 0xf0, 0};
    o = put_table(o, 0, tables, pat, sizeof pat);
    o = put_table(o, PMT_PID, tables++, pmt, sizeof pmt);
    pts &= (1ull << 33) - 1;
    uint8_t pes[14] = {0, 0, 1, 0xe0, 0, 0, 0x84, 0x80, 5, (uint8_t)(0x21 | (pts >> 29 & 14)), (uint8_t)(pts >> 22),
                       (uint8_t)(pts >> 14 | 1), (uint8_t)(pts >> 7), (uint8_t)(pts << 1 | 1)};
    uint64_t clock = (pts - 45000) & ((1ull << 33) - 1);
    size_t head = sizeof pes;
    for (bool first = true; head + len > 0; first = false, o += 188) {
        size_t field = first ? 8 : 0, room = 184 - field, left = head + len;
        if (left < room) field = 184 - left; // fill up
        o[0] = 0x47;
        put16(o + 1, (first ? 0x4000u : 0) | PICTURE_PID);
        o[3] = (uint8_t)((field ? 0x30 : 0x10) | (pictures++ & 15));
        if (field) {
            memset(o + 4, 0xff, field);
            o[4] = (uint8_t)(field - 1);
            if (field > 1) o[5] = first ? 0x10 : 0;
            if (first) {
                put32(o + 6, (uint32_t)(clock >> 1));
                put16(o + 10, (uint32_t)(clock & 1) << 15 | 0x7e00);
            }
        }
        uint8_t *p = o + 4 + field, *end = o + 188;
        memcpy(p, pes + sizeof pes - head, head);
        p += head;
        head = 0;
        memcpy(p, data, (size_t)(end - p));
        data += end - p;
        len -= (size_t)(end - p);
    }
    return (size_t)(o - out);
}
