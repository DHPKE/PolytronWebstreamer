// Encryption of RTP streams with the Privacy Encryption Protocol (VSF
// TR-10-13), protocol "RTP" and mode "AES-128-CTR". The server works out the
// key; this file only knows the key of one stream.
//
// The cipher adds a key stream that depends on key, start value (iv) and a
// counter. No counter value may be used twice with one key: whoever has both
// packets could calculate the pictures. So a sender writes down in its key
// file how far it may count before it does so, and a new process goes on from
// there. The steps are small enough for the distance the specification allows
// between two full counters (2^24, section 20.2).
#include "bridge.h"
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <unistd.h>
#ifdef HAVE_PEP
#include <openssl/evp.h>

#define RESERVE (1u << 22)
#define COUNTER_AT 57 // in the key file

struct pep {
    EVP_CIPHER_CTX *aes;
    uint8_t iv[8];
    int full_id, short_id, version, fd;
    uint64_t ctr, limit; // sending: the next value, and the first that is not reserved yet
    bool known;          // receiving: a full counter has come since the last gap
    uint64_t last;       // receiving: of the last packet
};

bool pep_available(void) { return true; }

// The file: key, iv, the two extension numbers, the version of the
// description, the counter; hexadecimal, on one line.
pep_t *pep_open(const char *path, bool sender) {
    pep_t *p = calloc(1, sizeof *p);
    char line[96] = "";
    uint8_t key[16];
    unsigned full, brief, version, x;
    unsigned long long ctr;
    if (!p) return NULL;
    p->fd = open(path, (sender ? O_RDWR : O_RDONLY) | O_CLOEXEC | O_NOFOLLOW);
    // Two senders must never count from the same place. The one before may need a moment to end.
    for (int i = 0; sender && p->fd >= 0 && flock(p->fd, LOCK_EX | LOCK_NB); i++) {
        if (i == 50) { complain("the key of this stream is still in use"); goto bad; }
        usleep(100000);
    }
    if (p->fd < 0 || pread(p->fd, line, sizeof line - 1, 0) < COUNTER_AT + 16) goto wrong;
    for (int i = 0; i < 24; i++) {
        if (sscanf(line + 2 * i + (i > 15), "%2x", &x) != 1) goto wrong;
        *(i < 16 ? key + i : p->iv + i - 16) = (uint8_t)x;
    }
    if (sscanf(line + 49, " %1x %1x %2x %16llx", &full, &brief, &version, &ctr) != 4 || !full || !brief || full > 14 || brief > 14 || full == brief) goto wrong;
    p->full_id = (int)full;
    p->short_id = (int)brief;
    p->version = (int)version;
    p->ctr = p->limit = ctr;
    p->aes = EVP_CIPHER_CTX_new();
    if (!p->aes || EVP_EncryptInit_ex(p->aes, EVP_aes_128_ctr(), NULL, key, NULL) != 1) goto wrong;
    explicit_bzero(key, sizeof key);
    explicit_bzero(line, sizeof line);
    if (!sender) {
        close(p->fd);
        p->fd = -1;
    }
    return p;
wrong:
    complain("the key file cannot be used");
bad:
    explicit_bzero(key, sizeof key);
    explicit_bzero(line, sizeof line);
    if (p->fd >= 0) close(p->fd);
    free(p);
    return NULL;
}

void pep_close(pep_t *p) {
    if (!p) return;
    EVP_CIPHER_CTX_free(p->aes);
    if (p->fd >= 0) close(p->fd);
    free(p);
}

static bool start(pep_t *p, uint64_t ctr) {
    uint8_t block[16];
    memcpy(block, p->iv, 8);
    put32(block + 8, (uint32_t)(ctr >> 32));
    put32(block + 12, (uint32_t)ctr);
    return EVP_EncryptInit_ex(p->aes, NULL, NULL, NULL, block) == 1;
}

static bool cipher(pep_t *p, uint8_t *out, const uint8_t *in, size_t n) {
    int done;
    return !n || (EVP_EncryptUpdate(p->aes, out, &done, in, (int)n) == 1 && done == (int)n);
}

size_t pep_seal(pep_t *p, bool full, const uint8_t *head, size_t head_len, const uint8_t *data, size_t len, size_t clear, uint8_t *out) {
    uint8_t *o = out;
    size_t rest = head_len - 12, secret = rest + len - clear;
    if (rest + len < clear) return 0;
    uint64_t blocks = secret ? (secret + 15) / 16 : 1; // also one with nothing to hide has a counter of its own
    if (p->limit - p->ctr < blocks) {
        char text[17];
        p->limit += RESERVE;
        snprintf(text, sizeof text, "%016llx", (unsigned long long)p->limit);
        if (pwrite(p->fd, text, 16, COUNTER_AT) != 16) { // without it the next process would start too low
            p->limit = p->ctr;
            return 0;
        }
    }
    memcpy(o, head, 12);
    o[0] |= 0x10;
    o += 12;
    if (full) {
        put32(o, 0xbede0004);
        put32(o + 4, (uint32_t)p->full_id << 28 | 14u << 24);
        put32(o + 8, 0); // the key does not change on the way
        put32(o + 12, (uint32_t)(p->ctr >> 32));
        put32(o + 16, (uint32_t)p->ctr);
        o += 20;
    } else {
        put32(o, 0xbede0001);
        put32(o + 4, (uint32_t)p->short_id << 28 | 2u << 24 | ((uint32_t)p->ctr & 0xffffff));
        o += 8;
    }
    if (!start(p, p->ctr)) return 0;
    p->ctr += blocks;
    // The clear part is the payload header. It may lie in the head, or be the beginning of the data.
    size_t in_head = clear < rest ? clear : rest, in_data = clear - in_head;
    memcpy(o, head + 12, in_head);
    if (!cipher(p, o + in_head, head + 12 + in_head, rest - in_head)) return 0;
    o += rest;
    if (in_data) memcpy(o, data, in_data);
    if (!cipher(p, o + in_data, data + in_data, len - in_data)) return 0;
    return (size_t)(o + len - out);
}

// The counter of a packet from its header extension (the data behind the four bytes of its own header).
static bool counter(pep_t *p, const uint8_t *e, size_t n, uint64_t *ctr) {
    for (size_t at = 0; at < n;) {
        int id = e[at] >> 4;
        size_t len = (size_t)(e[at] & 15) + 1;
        if (id == 0) { at++; continue; } // padding
        if (id == 15 || at + 1 + len > n) return false;
        const uint8_t *v = e + at + 1;
        if (id == p->full_id && len == 15) {
            *ctr = (uint64_t)get32(v + 7) << 32 | get32(v + 11);
            return p->known = true;
        }
        if (id == p->short_id && len == 3) {
            if (!p->known) return false;
            uint32_t low = (uint32_t)v[0] << 16 | (uint32_t)v[1] << 8 | v[2];
            *ctr = p->last;
            if ((*ctr & 0xffffff) >= low) *ctr += 1 << 24;
            *ctr = (*ctr & ~0xffffffull) | low;
            return true;
        }
        at += 1 + len;
    }
    return false;
}

bool pep_unseal(pep_t *p, const uint8_t *packet, int ext, uint8_t *payload, size_t len, size_t clear) {
    uint64_t ctr;
    if (!ext || get16(packet + ext) != 0xbede || !counter(p, packet + ext + 4, 4 * (size_t)get16(packet + ext + 2), &ctr)) return false;
    p->last = ctr; // any value will do: refusing smaller ones would let one damaged packet stop the stream for good
    if (clear >= len) return true; // nothing in it is encrypted
    if (!start(p, ctr)) return false;
    return cipher(p, payload + clear, payload + clear, len - clear);
}

void pep_gap(pep_t *p) { if (p) p->known = false; }

size_t pep_block(uint8_t *b, const pep_t *p) {
    if (!p) return 0;
    put32(b, 0x00110001);
    put32(b + 4, (uint32_t)p->version << 24 | (uint32_t)p->full_id << 16 | (uint32_t)p->short_id << 8);
    return 8;
}

#else
bool pep_available(void) { return false; }
pep_t *pep_open(const char *path, bool sender) {
    (void)path; (void)sender;
    complain("built without encryption");
    return NULL;
}
void pep_close(pep_t *p) { (void)p; }
size_t pep_seal(pep_t *p, bool full, const uint8_t *head, size_t head_len, const uint8_t *data, size_t len, size_t clear, uint8_t *out) {
    (void)p; (void)full; (void)head; (void)head_len; (void)data; (void)len; (void)clear; (void)out;
    return 0;
}
bool pep_unseal(pep_t *p, const uint8_t *packet, int ext, uint8_t *payload, size_t len, size_t clear) {
    (void)p; (void)packet; (void)ext; (void)payload; (void)len; (void)clear;
    return false;
}
void pep_gap(pep_t *p) { (void)p; }
size_t pep_block(uint8_t *b, const pep_t *p) { (void)b; (void)p; return 0; }
#endif

// The payload header of each format stays readable (section 20). For H.264
// and H.265 the specification does not say whether that includes the header of
// a fragment. The RTP formats call only the first one payload header (RFC 6184
// section 5.2, RFC 7798 section 4.2), so the fragment's is encrypted.
size_t pep_clear(const char *codec, const uint8_t *payload, size_t len) {
    if (!strcmp(codec, "jxs")) return 4;
    if (!strcmp(codec, "h264")) return 1;
    if (!strcmp(codec, "h265")) return 2;
    if (!strcmp(codec, "smpte291")) return ANC_HEAD;
    if (strcmp(codec, "raw")) return 0; // sound
    size_t at = 2;
    for (bool more = true; more; at += 6) {
        if (at + 6 > len) return len; // nothing to read in this one
        more = payload[at + 4] & 0x80;
    }
    return at;
}
