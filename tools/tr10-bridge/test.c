// Checks against the worked examples in the specifications: make test
#include "bridge.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int failed;
#define CHECK(x) do { if (!(x)) { printf("FAILED line %d: %s\n", __LINE__, #x); failed = 1; } } while (0)

int main(void) {
    uint8_t b[512], m[128];
    // TR-10-3 section 12
    audio_t a = {.bits = 24, .channels = 8, .ptime_us = 125, .order = "SMPTE2110.(U08)"};
    size_t n = audio_block(m, &a);
    CHECK(n == 36 && get16(m) == 2 && get16(m + 2) == 8 && get32(m + 4) == 48000 && m[8] == 24 && m[9] == 8 && get16(m + 10) == 125);
    CHECK(get32(m + 16) == 4 && memcmp(m + 20, "SMPTE2110.(U08)\0", 16) == 0);
    info_clock("localmac=00-20-FC-32-2F-40", "sender");
    n = build_report(b, 2345, 1666377592 * SEC + 777737730, 4070650991u, 9000560, 432026880, m, n, NULL);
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
            size_t len = build_report(r, 1, 0, 0, 0, 0, both, 44, "abc");
            const char *p = protection(r, len);
            CHECK((p != NULL) == (type == 0x10 || type == 0x11));
            for (size_t cut = 0; cut < len; cut++) CHECK(!protection(r, cut) || cut >= 152);
            put16(r + 114, 0xffff);
            CHECK(!protection(r, len));
        }
    }
    size_t with = build_report(b, 1, 0, 0, 0, 0, m, 36, "abc");
    CHECK(with == 148 + 16 && b[148] == 0x81 && b[149] == 202 && get16(b + 150) == 3 && b[156] == 1 && b[157] == 3 && b[161] == 0);

    // TR-10-2 section 11; without a cable as source, so the pixel clock counts visible pixels only
    video_t v = {.codec = "raw", .w = 1920, .h = 1080, .rn = 60000, .rd = 1001, .depth = 10,
                 .sampling = "YCbCr-4:2:2", .colorimetry = "BT709", .tcs = "SDR", .range = "NARROW"};
    n = video_block(m, &v, 0, 0);
    CHECK(n == 92 && get16(m) == 1 && get16(m + 2) == 22 && strcmp((char *)m + 4, "YCbCr-4:2:2") == 0);
    CHECK(m[20] == 10 && m[21] == 0x80 && m[22] == 1 && m[23] == 1 && strcmp((char *)m + 24, "NARROW") == 0);
    CHECK(strcmp((char *)m + 36, "BT709") == 0 && strcmp((char *)m + 56, "SDR") == 0 && get16(m + 72) == 1920 && get16(m + 74) == 1080);
    CHECK(get32(m + 76) >> 10 == 60000 && (get32(m + 76) & 1023) == 1001 && get32(m + 84) == 124291708);
    n = build_report(b, 3254, 0, 0, 0, 0, m, n, NULL);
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
    printf(failed ? "FAILED\n" : "ok\n");
    return failed;
}
