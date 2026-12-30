// tr10-bridge: pictures and sound over IP as described by the Video Services
// Forum in TR-10 (built on SMPTE ST 2110) for the Polytron Webstreamer.
//
//   tr10-bridge check
//   tr10-bridge send    [--video … --video-group A:P] [--audio … --audio-group A:P] --if ADDR -- ffmpeg ARGS...
//   tr10-bridge receive [the same options]                                          --if ADDR -- ffmpeg ARGS... (with @TR10_INPUT@)
//   tr10-bridge probe   [the same options]                                          --if ADDR
//
// Ancillary data (--data) is a third stream with the options of the others.
//
// FFmpeg writes (send) raw pictures to descriptor 3 and s32le sound with 48 kHz
// to 4, or reads (receive) them from 5 and 6. With --bursts ts it also writes
// undecoded AC-3 as MPEG-TS to 7. Ancillary data only comes from a receiving
// tr10-bridge around FFmpeg, on 8. The server reads the JSON lines on
// stdout. For H.264 and H.265 a second FFmpeg encodes (send --encoder, see
// send.c), and the receiving one gets MPEG-TS instead of raw pictures.
// With --if2 and the options that end with 2 a stream takes a second path too,
// over another network port (SMPTE ST 2022-7).
// The settings of a stream come from the server, which also writes
// and reads the SDP; this program never sees one.
#define _GNU_SOURCE
#include "bridge.h"
#include <arpa/inet.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define BRIDGE_VERSION 11

static int usage(const char *wrong) {
    if (wrong) complain("wrong or missing: %s", wrong);
    fprintf(stderr,
            "usage: tr10-bridge check\n"
            "       tr10-bridge send|receive|probe --if ADDR [--ttl N] [--phc /dev/ptp0] [--refclk TEXT]\n"
            "         --video jxs|raw|h264|h265 --size WxH --rate N/D [--interlaced] [--bpp 4] [--in yuv420p|yuv422p|yuv422p10le|gbrp]\n"
            "         [--sampling YCbCr-4:2:2|RGB] [--colorimetry BT709] [--tcs SDR] [--range NARROW] --video-group ADDR:PORT [--video-source ADDR] [--video-pt 96]\n"
            "         --audio L24|L16|AM824 [--channels 2] [--ptime 1000] [--order 'SMPTE2110.(ST)'] --audio-group ADDR:PORT [--audio-source ADDR] [--audio-pt 97]\n"
            "         [--kbit N --encoder COUNT ffmpeg ARGS...] [--params HEX] [--video-key FILE] [--audio-key FILE] [--video-fec] [--audio-fec] [--sound-map FILE] [-- ffmpeg ARGS...]\n"
            "         --data smpte291 --data-group ADDR:PORT [--data-source ADDR] [--data-pt 98] [--data-key FILE] [--data-fec],\n"
            "         with [--data-given] [--reshaped] when sending, [--pass-data] when receiving\n"
            "         AM824: [--bursts ts|helper] when sending, [--pass] [--decoder COUNT ffmpeg ARGS...] when receiving\n"
            "         [--places FILE] when sending, instead of the groups and keys: they can change then, see places.c\n"
            "         for a second path: --if2 ADDR, --video-group2, --video-source2, --video-pt2, --audio-group2, --audio-source2, --audio-pt2, and the same for data\n");
    return 2;
}

// The end of an option such as --video-group2.
static bool path_option(const char *name, path_t *p, const char *x) {
    if (!strcmp(name, "group") || !strcmp(name, "group2")) return read_group(x, &p->to);
    if (!strcmp(name, "source") || !strcmp(name, "source2")) return inet_pton(AF_INET, x, &p->source) == 1;
    if (!strcmp(name, "pt") || !strcmp(name, "pt2")) return (p->pt = atoi(x)) >= 96 && p->pt < 128;
    return false;
}

// Puts the paths that have a group first, and returns how many there are. -1: the network port is missing.
static int settle(path_t p[2], const struct in_addr port[2], path_t out[2]) {
    int n = 0;
    for (int k = 0; k < 2; k++) {
        if (!p[k].to.sin_port) continue;
        if (!port[k].s_addr) return -1;
        out[n] = p[k];
        out[n++].ifaddr = port[k];
    }
    return n;
}

// Parameter sets as hexadecimal digits, with a comma between them; they get start codes.
static uint8_t params[4096];
static size_t params_len;
static bool read_params(const char *s) {
    for (bool first = true; *s; s += 2) {
        if (first || *s == ',') {
            if (params_len + 4 > sizeof params) return false;
            memcpy(params + params_len, "\0\0\0\1", 4);
            params_len += 4;
            if (!first) s++;
            first = false;
        }
        unsigned x;
        int used = 0;
        if (params_len == sizeof params || sscanf(s, "%2x%n", &x, &used) != 1 || used != 2) return false;
        params[params_len++] = (uint8_t)x;
    }
    return params_len > 0;
}

// Of an option such as --audio-group the kind and the rest behind it, else KINDS.
static int kind_of(const char *o, const char **rest) {
    for (int k = 0; k < KINDS; k++) {
        size_t n = strlen(kinds[k]);
        if (strncmp(o, "--", 2) || strncmp(o + 2, kinds[k], n) || o[2 + n] != '-') continue;
        *rest = o + 3 + n;
        return k;
    }
    return KINDS;
}

#define TEXT(field, value) (snprintf(field, sizeof field, "%s", value) < (int)sizeof field)

int main(int argc, char **argv) {
    if (argc < 2) return usage(NULL);
    const char *cmd = argv[1];
    if (strcmp(cmd, "check") == 0) {
        emit("{\"version\":%d,\"jxs\":%s,\"pep\":%s}", BRIDGE_VERSION, jxs_available() ? "true" : "false", pep_available() ? "true" : "false");
        return 0;
    }
    static video_t v = {.pt = VIDEO_PT, .input = "yuv420p", .bpp = 4, .sampling = "YCbCr-4:2:2", .colorimetry = "BT709", .tcs = "SDR", .range = "NARROW"};
    static audio_t a = {.pt = AUDIO_PT, .channels = 2, .ptime_us = 1000};
    static data_t d = {0};
    static net_t n = {.ttl = 16, .dscp_video = 36, .dscp_audio = 34};
    path_t paths[KINDS][2] = {{{.pt = VIDEO_PT}, {.pt = VIDEO_PT}}, {{.pt = AUDIO_PT}, {.pt = AUDIO_PT}}, {{.pt = DATA_PT}, {.pt = DATA_PT}}};
    pep_t **const keys[KINDS] = {&v.pep, &a.pep, &d.pep};
    bool *const fec[KINDS] = {&v.fec, &a.fec, &d.fec};
    struct in_addr port[2] = {0};
    char **coder = NULL; // a second FFmpeg: the encoder of the pictures, or the decoder of the sound
    bursts_t bursts = NO_BURSTS;
    bool pass = false, pass_data = false, data = false;
    const char *phc = NULL, *refclk = "localmac=00-00-00-00-00-00";
    int i = 2;
    for (; i < argc; i++) {
        const char *o = argv[i];
        if (strcmp(o, "--") == 0) { i++; break; }
        if (strcmp(o, "--interlaced") == 0) { v.interlaced = true; continue; }
        if (strcmp(o, "--pass") == 0) { pass = true; continue; }
        if (strcmp(o, "--pass-data") == 0) { pass_data = true; continue; }
        if (strcmp(o, "--data-given") == 0) { d.given = true; continue; }
        if (strcmp(o, "--reshaped") == 0) { d.reshaped = true; continue; }
        const char *rest;
        int kind = kind_of(o, &rest);
        if (kind < KINDS && strcmp(rest, "fec") == 0) { *fec[kind] = true; continue; }
        const char *x = i + 1 < argc ? argv[++i] : "";
        bool ok = false;
        if (strcmp(o, "--if") == 0) ok = inet_pton(AF_INET, x, &port[0]) == 1;
        else if (strcmp(o, "--if2") == 0) ok = inet_pton(AF_INET, x, &port[1]) == 1;
        else if (kind < KINDS && strcmp(rest, "key") == 0) {
            if (!(*keys[kind] = pep_open(x, strcmp(cmd, "send") == 0))) return 1;
            ok = true;
        }
        else if (kind < KINDS) ok = path_option(rest, &paths[kind][o[strlen(o) - 1] == '2'], x);
        else if (strcmp(o, "--ttl") == 0) ok = (n.ttl = atoi(x)) > 0 && n.ttl < 256;
        else if (strcmp(o, "--phc") == 0) { phc = x; ok = true; }
        else if (strcmp(o, "--refclk") == 0) { refclk = x; ok = *x && strlen(x) <= 64; }
        else if (strcmp(o, "--video") == 0) ok = TEXT(v.codec, x) && (!strcmp(x, "jxs") || !strcmp(x, "raw") || !strcmp(x, "h264") || !strcmp(x, "h265"));
        else if (strcmp(o, "--kbit") == 0) ok = (v.kbit = atoi(x)) >= 100 && v.kbit <= 1000000;
        else if (strcmp(o, "--params") == 0) ok = read_params(x);
        else if (strcmp(o, "--encoder") == 0 || strcmp(o, "--decoder") == 0) { // its arguments, after their number
            int count = atoi(x);
            if ((ok = !coder && count > 0 && count <= argc - i - 1)) {
                coder = calloc((size_t)count + 1, sizeof *coder);
                if (!coder) return 1;
                for (int k = 0; k < count; k++) coder[k] = argv[++i];
            }
        }
        else if (strcmp(o, "--in") == 0) ok = TEXT(v.input, x) && (!strcmp(x, "yuv420p") || !strcmp(x, "yuv422p") || !strcmp(x, "yuv422p10le") || !strcmp(x, "gbrp"));
        else if (strcmp(o, "--size") == 0)
            ok = sscanf(x, "%dx%d", &v.w, &v.h) == 2 && v.w >= 64 && v.h >= 64 && v.w <= 8192 && v.h <= 8192 && v.w % 2 == 0 && v.h % 2 == 0;
        else if (strcmp(o, "--rate") == 0)
            ok = sscanf(x, "%d/%d", &v.rn, &v.rd) == 2 && v.rn > 0 && v.rn < 1 << 22 && v.rd > 0 && v.rd < 1024 && v.rn / v.rd <= 240 && v.rn >= v.rd;
        else if (strcmp(o, "--bpp") == 0) ok = (v.bpp = atof(x)) >= 1 && v.bpp <= 12;
        else if (strcmp(o, "--sampling") == 0) ok = TEXT(v.sampling, x) && (!strcmp(x, "YCbCr-4:2:2") || !strcmp(x, "RGB") || !strcmp(x, "YCbCr-4:2:0"));
        else if (strcmp(o, "--colorimetry") == 0) ok = TEXT(v.colorimetry, x);
        else if (strcmp(o, "--tcs") == 0) ok = TEXT(v.tcs, x);
        else if (strcmp(o, "--range") == 0) ok = TEXT(v.range, x);
        else if (strcmp(o, "--audio") == 0) {
            a.aes3 = !strcmp(x, "AM824");
            a.bits = !strcmp(x, "L24") || a.aes3 ? 24 : !strcmp(x, "L16") ? 16 : 0;
            ok = a.bits;
        }
        else if (strcmp(o, "--data") == 0) ok = data = !strcmp(x, "smpte291");
        else if (strcmp(o, "--bursts") == 0) ok = (bursts = !strcmp(x, "ts") ? FROM_TS : !strcmp(x, "helper") ? FROM_HELPER : NO_BURSTS) != NO_BURSTS;
        else if (strcmp(o, "--channels") == 0) ok = (a.channels = atoi(x)) >= 1 && a.channels <= 64;
        else if (strcmp(o, "--ptime") == 0) ok = (a.ptime_us = atoi(x)) == 1000 || a.ptime_us == 125;
        else if (strcmp(o, "--sound-map") == 0) {
            if (!(ok = a.mapped = sound_map_open(x))) { complain("the sound map cannot be read"); return 1; }
        }
        else if (strcmp(o, "--places") == 0) { n.places = x; ok = !strcmp(cmd, "send"); }
        else if (strcmp(o, "--order") == 0) ok = TEXT(a.order, x);
        if (!ok) return usage(o);
    }
    if (n.places) {
        if (!read_places(n.places, n.place)) { complain("the file with the addresses cannot be read"); return 1; }
        for (int k = 0; k < KINDS; k++) {
            for (int j = 0; j < 2; j++) paths[k][j].to = n.place[k].to[j];
            if (*n.place[k].key && !(*keys[k] = pep_open(n.place[k].key, true))) return 1;
        }
    }
    else for (int k = 0; k < KINDS; k++) n.place[k].on = true;
    bool rgb = !strcmp(v.sampling, "RGB");
    v.depth = rgb || !strcmp(v.sampling, "YCbCr-4:2:0") ? 8 : 10;
    video_t *video = *v.codec ? &v : NULL;
    audio_t *audio = a.bits ? &a : NULL;
    if ((v.paths = settle(paths[VIDEO], port, v.path)) < 0 || (a.paths = settle(paths[AUDIO], port, a.path)) < 0 ||
        (d.paths = settle(paths[DATA], port, d.path)) < 0) return usage("--if or --if2");
    n.two = port[1].s_addr != 0;
    memcpy(n.port, port, sizeof port);
    v.pt = paths[VIDEO][0].pt;
    a.pt = paths[AUDIO][0].pt;
    d.pt = paths[DATA][0].pt;
    d.rn = v.rn;
    d.rd = v.rd;
    if (!video && !audio && !(data && !strcmp(cmd, "send"))) return usage("--video or --audio");
    if (data && (!v.rn || (!d.paths && n.place[DATA].on) || (!video && strcmp(cmd, "send")))) return usage("--rate, --data-group or --video for --data");
    if (video && (!v.w || !v.rn || (!v.paths && n.place[VIDEO].on))) return usage("--size, --rate or --video-group");
    if (video && !strcmp(cmd, "send") && rgb != !strcmp(v.input, "gbrp")) return usage("--in for this --sampling");
    if (video && !strcmp(cmd, "send") && is_coded(video) && (!coder || !v.kbit || strcmp(v.input, "yuv420p"))) return usage("--encoder, --kbit or --in");
    if (video && !is_coded(video) && !strcmp(v.sampling, "YCbCr-4:2:0")) return usage("--sampling");
    if (video && !strcmp(v.codec, "jxs") && !jxs_available()) { complain("built without JPEG XS"); return 1; }
    if (!*a.order) strcpy(a.order, a.aes3 ? "SMPTE2110.(AES3)" : "SMPTE2110.(ST)");
    if (audio && ((!a.paths && n.place[AUDIO].on) || (int64_t)a.channels * (a.aes3 ? 4 : a.bits / 8) * 48 * a.ptime_us / 1000 > 1440 - (a.pep ? PEP_HEADER : 0) - (a.fec && !strcmp(cmd, "send") ? FEC_HEADER : 0))) return usage("--audio-group, or too many channels");
    if (a.aes3 && a.channels % 2) return usage("--channels, which must be even for AM824");
    if ((bursts || pass) && !a.aes3) return usage("--audio AM824 for --bursts and --pass");
    if ((a.mapped || a.aes3) && !strcmp(cmd, "send") && a.channels != 2) return usage("--channels, which must be 2 for this");
    if (!clock_open(phc)) return 1;
    info_clock(refclk, NULL);
    if (strcmp(cmd, "send") == 0 && i < argc) return run_send(&n, video, audio, data ? &d : NULL, bursts, argv + i, coder);
    if (strcmp(cmd, "receive") == 0 && i < argc) return run_receive(video, audio, data ? &d : NULL, params, params_len, coder, pass, pass_data, argc - i, argv + i);
    if (strcmp(cmd, "probe") == 0) return run_probe(video, audio);
    return usage("command");
}
