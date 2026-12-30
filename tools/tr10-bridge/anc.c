// Ancillary data (SMPTE ST 291-1) such as subtitles, one packet after the
// other in RTP packets as RFC 8331 describes. What is in them is not looked
// at, only whether it belongs into such a stream.
#include "bridge.h"
#include <string.h>

// The word of 10 bits at place i, counted from the DID.
static uint32_t word(const uint8_t *b, int i) {
    int bit = 32 + 10 * i;
    return (get16(b + bit / 8) >> (6 - bit % 8)) & 0x3ff;
}

// Bytes of a packet with so many user words, filled up to a full 32-bit word.
static int size_of(int words) { return 4 + (10 * (3 + words + 1) + 31) / 32 * 4; }

static bool sound_words(const uint8_t *b, int words) {
    uint32_t sum = 0;
    for (int i = 0; i < 3 + words; i++) sum += word(b, i);
    return (sum & 0x1ff) == (word(b, 3 + words) & 0x1ff);
}

// Embedded sound and what controls it, error checks of the cable, deleted
// packets and the format of the cable must stay behind (TR-10-4 section 7).
static bool wanted(uint32_t did, uint32_t sdid) {
    if (did == 0x00 || did == 0x80 || did == 0x84 || did == 0x88 || did == 0xf4) return false;
    if ((did >= 0xa0 && did <= 0xa7) || (did >= 0xe0 && did <= 0xe7) || (did >= 0xec && did <= 0xef) || did >= 0xf8) return false;
    return did != 0x41 || sdid != 0x01;
}

bool anc_shape(const uint8_t *b) { return (word(b, 0) & 0xff) == 0x41 && (word(b, 1) & 0xff) == 0x05; }

int anc_take(const uint8_t *b, int len, void (*give)(const uint8_t *packet, int len)) {
    if (len < ANC_HEAD || b[5] >> 6 == 1) return 0;
    int end = ANC_HEAD + (int)get16(b + 2), given = 0;
    if (end > len) return 0;
    for (int left = b[4], at = ANC_HEAD; left > 0 && at + size_of(0) <= end; left--) {
        const uint8_t *q = b + at;
        int words = (int)(word(q, 2) & 0xff), size = size_of(words), over = (size - 4) * 8 - 10 * (4 + words);
        if (at + size > end) break;
        at += size;
        if (!sound_words(q, words) || !wanted(word(q, 0) & 0xff, word(q, 1) & 0xff)) continue;
        uint8_t out[ANC_MOST];
        memcpy(out, q, (size_t)size);
        // The pictures are sent in another size and never in fields, so the
        // line this came from says nothing any more. The channel (C) stays.
        put32(out, (get32(q) & 0x80000000u) | 0x7ffu << 20 | 0xfffu << 8);
        put32(out + size - 4, get32(out + size - 4) >> over << over);
        give(out, size);
        given++;
    }
    return given;
}

void anc_head(uint8_t *b, uint32_t high, int count, size_t len) {
    put16(b, high);
    put16(b + 2, (uint32_t)len);
    put32(b + 4, (uint32_t)count << 24); // no field: the pictures are progressive
}
