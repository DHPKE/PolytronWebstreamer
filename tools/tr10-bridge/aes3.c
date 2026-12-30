// AES3 over IP (TR-10-12, SMPTE ST 2110-31): sound with the bits a digital
// cable carries around it. Two channels are either plain sound or, together,
// undecoded sound such as Dolby in bursts (SMPTE ST 337): Pa and Pb to find
// it, Pc with its type, Pd with its length, then the data, then zeros.
// Played as plain sound a burst is loud noise, so whatever is not known to be
// plain sound stays silent.
#include "bridge.h"
#include <stdlib.h>
#include <string.h>

// The sync words with 16, 20 and 24 bits, as they stand in the 24 data bits.
static const uint32_t PA[3] = {0xF87200, 0x6F8720, 0x96F872}, PB[3] = {0x4E1F00, 0x54E1F0, 0xA54E1F};

uint32_t aes3_word(const uint8_t status[24], int at, bool second, bool data, uint32_t bits) {
    uint32_t w = (bits & 0xffffff) | (uint32_t)(status[at / 8] >> at % 8 & 1) << 26 | (uint32_t)data << 24;
    w |= (uint32_t)__builtin_parity(w) << 27; // over the data and the V, U and C bits
    if (!second) w |= (at == 0 ? 3u : 1u) << 28; // block start and frame start
    return w;
}

// The 192 bits that describe the sound, from the lowest bit of the first byte
// on. The tables of the standard (EBU Tech 3250) list them in that order too, so
// their "0 1" for 48 kHz in bits 6 and 7 is 0x80. The test tool of the IPMX
// package reads such fields the other way round and is wrong.
void aes3_status(uint8_t s[24], bool data) {
    memset(s, 0, 24);
    s[0] = data ? 0x83 : 0x81; // professional, 48 kHz
    s[2] = data ? 0x08 : 0x2c; // the length of a word: 16 bits for data, 24 for sound
    aes3_crc(s);
}

void aes3_crc(uint8_t s[24]) {
    uint8_t crc = 0xff;
    for (int i = 0; i < 23 * 8; i++) {
        bool bit = (crc ^ s[i / 8] >> i % 8) & 1;
        crc >>= 1;
        if (bit) crc ^= 0xb8;
    }
    s[23] = crc;
}

// ---- Dolby ----

// The size of the AC-3 or E-AC-3 frame at b in bytes, 0: there is none with 48 kHz.
size_t dolby_frame(const uint8_t *b, size_t n) {
    static const uint16_t kbit[19] = {32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640};
    if (n < 8 || b[0] != 0x0b || b[1] != 0x77 || b[4] >> 6) return 0;
    int version = b[5] >> 3;
    if (version > 10) return version > 16 ? 0 : ((size_t)(b[2] & 7) << 8 | b[3]) * 2 + 2;
    int code = (b[4] & 63) / 2;
    return code < 19 ? kbit[code] * 4u : 0;
}

static bool checked(const uint8_t *b, size_t n) {
    uint32_t crc = 0;
    for (size_t i = 0; i < n; i++) {
        crc ^= (uint32_t)b[i] << 8;
        for (int k = 0; k < 8; k++) crc = crc & 0x8000 ? crc << 1 ^ 0x8005 : crc << 1;
        crc &= 0xffff;
    }
    return crc == 0;
}

// Packs the frames of a burst for FFmpeg, the way a consumer's cable carries
// them (IEC 61937): so each comes back decoded at once and none is swallowed.
// out needs DOLBY_PACKED bytes. 0: a frame is damaged, or they are not the
// 1536 samples a burst stands for.
size_t dolby_pack(const uint8_t *b, size_t n, uint8_t *out) {
    int blocks = 0;
    size_t used = 0, len = 0;
    uint8_t *head = NULL;
    for (size_t at = 0, size; at < n; at += size, len += size) {
        const uint8_t *f = b + at;
        if (!(size = dolby_frame(f, n - at)) || size > n - at || !checked(f + 2, size - 2)) return 0;
        bool plus = f[5] >> 3 > 10;
        size_t room = plus ? 24576 : 6144;
        // The first two bits after the sync word: 1 is a part that belongs to the frame before, such as the
        // rear channels; then the number of the programme. Only the first programme counts.
        if (!plus || (f[2] >> 6 != 1 && !(f[2] >> 3 & 7))) {
            if (blocks >= 6) return 0;
            blocks += plus ? (const int[]){1, 2, 3, 6}[f[4] >> 4 & 3] : 6;
            head = out + used;
            used += room;
            len = 0;
            memset(head, 0, room);
            memcpy(head, plus ? "\x72\xf8\x1f\x4e\x15" : "\x72\xf8\x1f\x4e\x01", 5);
        }
        if (!head || 8 + len + size > room) return 0;
        for (size_t i = 0; i < size; i++) head[8 + ((len + i) ^ 1)] = f[i];
        size_t length = (len + size) * (plus ? 1 : 8); // in bytes there, in bits here
        head[6] = (uint8_t)length;
        head[7] = (uint8_t)(length >> 8);
    }
    return blocks == 6 ? used : 0;
}

// Packs an AC-3 frame into a burst.
bool burst_ac3(burst_t *t, const uint8_t *frame, size_t n) {
    if (n % 2 || n / 2 + 4 > BURST_WORDS || dolby_frame(frame, n) != n || frame[5] >> 3 > 10) return false;
    t->word[0] = PA[0];
    t->word[1] = PB[0];
    t->word[2] = ((uint32_t)(frame[5] & 7) << 8 | BURST_AC3) << 8; // with the kind of service
    t->word[3] = (uint32_t)(n * 8) << 8;
    for (size_t i = 0; i < n / 2; i++) t->word[4 + i] = get16(frame + 2 * i) << 8;
    t->words = (int)(n / 2 + 4);
    return true;
}

uint32_t burst_type(const burst_t *t) { return t->word[2] >> 8 & 31; }

int burst_samples(const burst_t *t) {
    uint32_t type = burst_type(t);
    return type == BURST_AC3 || type == BURST_EAC3 || type == BURST_EAC3_HDMI ? 1536 : 0;
}

static int bits_of(const burst_t *t) { return t->word[0] == PA[1] ? 20 : t->word[0] == PA[2] ? 24 : 16; }

static uint32_t length_of(const burst_t *t) { // in bits
    return (t->word[3] >> (24 - bits_of(t))) * (burst_type(t) == BURST_EAC3_HDMI ? 8 : 1);
}

// The data of a burst as bytes; returns their number.
size_t burst_bytes(const burst_t *t, uint8_t *out, size_t cap) {
    int bits = bits_of(t), have = 0;
    size_t n = 0, want = length_of(t) / 8;
    uint64_t hold = 0;
    for (int i = 4; i < t->words; i++) {
        hold = hold << bits | t->word[i] >> (24 - bits);
        for (have += bits; have >= 8; have -= 8)
            if (n < want && n < cap) out[n++] = (uint8_t)(hold >> (have - 8));
    }
    return n;
}

// How many words the burst has that begins with these four.
static int burst_length(const burst_t *t) {
    uint32_t bits = (uint32_t)bits_of(t), words = 4 + (length_of(t) + bits - 1) / bits;
    return words > BURST_WORDS ? 0 : (int)words;
}

// ---- reading ----

void aes3_reset(aes3_t *a) {
    *a = (aes3_t){.at = -1, .burst = a->burst};
}

void aes3_lost(aes3_t *a) {
    a->at = -1;
    a->part.words = 0;
    a->last[0] = a->last[1] = 0;
}

// Takes one frame, both words, which plays at sample 'now'. True: it is plain sound.
bool aes3_take(aes3_t *a, uint32_t first, uint32_t second, int64_t now) {
    // The description: the second bit says that this is no plain sound.
    if (first >> 29 & 1) {
        if (a->at == AES3_BLOCK) a->marked = a->mark;
        a->at = 0;
    }
    if (a->at == 1) a->mark = first >> 26 & 1;
    a->at = a->at >= 0 && a->at < AES3_BLOCK ? a->at + 1 : -1;

    uint32_t w[2] = {first & 0xffffff, second & 0xffffff};
    burst_t *t = &a->part;
    bool begins = false, apart = false; // apart: each channel carries bursts of its own, which nobody needs here
    for (int m = 0; m < 3; m++) {
        begins |= w[0] == PA[m] && w[1] == PB[m];
        for (int k = 0; k < 2; k++) apart |= a->last[k] == PA[m] && w[k] == PB[m];
    }
    a->last[0] = w[0];
    a->last[1] = w[1];
    if (a->since < BURST_APART) a->since++;
    if (apart || begins || t->words) a->since = 0;
    if (begins && !t->words) {
        t->at = now;
        t->word[0] = w[0];
        t->word[1] = w[1];
        t->words = 2;
    } else {
        for (int k = 0; k < 2 && t->words; k++) {
            t->word[t->words++] = w[k];
            if (t->words == 4) a->want = burst_length(t);
            if (t->words < 4 || t->words < a->want) continue;
            if (a->want && a->burst) a->burst(t);
            t->words = 0;
        }
    }
    return !a->mark && !a->marked && a->since >= BURST_APART;
}

// ---- Dolby from FFmpeg, as a small MPEG-TS ----

// Reads the only stream there is. Every frame comes as a packet with its time.
bool ts_take(ts_t *s, const uint8_t *p, void (*frame)(int64_t pts, const uint8_t *b, size_t n)) {
    if (p[0] != 0x47) return false;
    int pid = (int)(get16(p + 1) & 0x1fff), at = 4;
    if (p[3] & 0x20) at += 1 + p[4];
    if (!(p[3] & 0x10) || at >= 188 || pid < 0x100 || pid == 0x1fff) return true; // a table or stuffing
    if (s->pid && pid != s->pid) return true;
    if (p[1] & 0x40) {
        if (188 - at < 14 || get32(p + at) >> 8 != 1 || p[at + 3] != 0xbd) return true;
        const uint8_t *h = p + at;
        s->pid = pid;
        s->len = 0;
        s->on = h[7] & 0x80;
        s->pts = (int64_t)(h[9] >> 1 & 7) << 30 | (int64_t)(get16(h + 10) >> 1) << 15 | get16(h + 12) >> 1;
        at += 9 + h[8];
    }
    if (!s->on || at >= 188) return true;
    size_t n = (size_t)(188 - at);
    if (s->len + n > sizeof s->data) { s->on = false; return true; }
    memcpy(s->data + s->len, p + at, n);
    s->len += n;
    for (size_t size; s->len >= 8;) {
        if (!(size = dolby_frame(s->data, s->len)) || size > sizeof s->data) { s->on = false; break; }
        if (s->len < size) break;
        // 33 bits of 90 kHz last for 26 hours.
        int64_t d = (s->pts - s->before) & 0x1ffffffff;
        s->time += d >= 0x100000000 ? d - 0x200000000 : d;
        s->before = s->pts;
        frame(s->time, s->data, size);
        s->pts = (s->pts + 1536 * 90 / 48) & 0x1ffffffff;
        memmove(s->data, s->data + size, s->len -= size);
    }
    return true;
}
