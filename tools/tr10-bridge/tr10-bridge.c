// tr10-bridge: pictures and sound over IP as described by the Video Services
// Forum in TR-10 (built on SMPTE ST 2110) for the Polytron Webstreamer.
//
//   tr10-bridge check
//   tr10-bridge send    [--video … --video-group A:P] [--audio … --audio-group A:P] --if ADDR -- ffmpeg ARGS...
//   tr10-bridge receive [the same options]                                          --if ADDR -- ffmpeg ARGS... (with @TR10_INPUT@)
//   tr10-bridge probe   [the same options]                                          --if ADDR
//
// FFmpeg writes (send) raw pictures to descriptor 3 and s32le sound with 48 kHz
// to 4, or reads (receive) them from 5 and 6. The server reads the JSON lines on
// stdout. For H.264 and H.265 a second FFmpeg encodes (send --encoder, see
// send.c), and the receiving one gets MPEG-TS instead of raw pictures.
// The settings of a stream come from the server, which also writes
// and reads the SDP; this program never sees one.
#define _GNU_SOURCE
#include "bridge.h"
#include <arpa/inet.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define BRIDGE_VERSION 4

static int usage(const char *wrong) {
    if (wrong) complain("wrong or missing: %s", wrong);
    fprintf(stderr,
            "usage: tr10-bridge check\n"
            "       tr10-bridge send|receive|probe --if ADDR [--ttl N] [--phc /dev/ptp0] [--refclk TEXT]\n"
            "         --video jxs|raw|h264|h265 --size WxH --rate N/D [--interlaced] [--bpp 4] [--in yuv420p|yuv422p|yuv422p10le|gbrp]\n"
            "         [--sampling YCbCr-4:2:2|RGB] [--colorimetry BT709] [--tcs SDR] [--range NARROW] --video-group ADDR:PORT [--video-source ADDR] [--video-pt 96]\n"
            "         --audio L24|L16 [--channels 2] [--ptime 1000] [--order 'SMPTE2110.(ST)'] --audio-group ADDR:PORT [--audio-source ADDR] [--audio-pt 97]\n"
            "         [--kbit N --encoder COUNT ffmpeg ARGS...] [--params HEX] [--video-key FILE] [--audio-key FILE] [-- ffmpeg ARGS...]\n");
    return 2;
}

static bool group(const char *s, struct sockaddr_in *to) {
    char host[64];
    int port;
    if (sscanf(s, "%63[0-9.]:%d", host, &port) != 2 || port < 1024 || port > 65534) return false;
    *to = (struct sockaddr_in){.sin_family = AF_INET, .sin_port = htons((uint16_t)port)};
    return inet_pton(AF_INET, host, &to->sin_addr) == 1;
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

#define TEXT(field, value) (snprintf(field, sizeof field, "%s", value) < (int)sizeof field)

int main(int argc, char **argv) {
    if (argc < 2) return usage(NULL);
    const char *cmd = argv[1];
    if (strcmp(cmd, "check") == 0) {
        emit("{\"version\":%d,\"jxs\":%s,\"pep\":%s}", BRIDGE_VERSION, jxs_available() ? "true" : "false", pep_available() ? "true" : "false");
        return 0;
    }
    static video_t v = {.pt = VIDEO_PT, .input = "yuv420p", .bpp = 4, .sampling = "YCbCr-4:2:2", .colorimetry = "BT709", .tcs = "SDR", .range = "NARROW"};
    static audio_t a = {.pt = AUDIO_PT, .channels = 2, .ptime_us = 1000, .order = "SMPTE2110.(ST)"};
    static net_t n = {.ttl = 16, .dscp_video = 36, .dscp_audio = 34};
    char **encoder = NULL;
    const char *phc = NULL, *refclk = "localmac=00-00-00-00-00-00";
    int i = 2;
    for (; i < argc; i++) {
        const char *o = argv[i];
        if (strcmp(o, "--") == 0) { i++; break; }
        if (strcmp(o, "--interlaced") == 0) { v.interlaced = true; continue; }
        const char *x = i + 1 < argc ? argv[++i] : "";
        bool ok = false;
        if (strcmp(o, "--if") == 0) ok = inet_pton(AF_INET, x, &n.ifaddr) == 1;
        else if (strcmp(o, "--ttl") == 0) ok = (n.ttl = atoi(x)) > 0 && n.ttl < 256;
        else if (strcmp(o, "--phc") == 0) { phc = x; ok = true; }
        else if (strcmp(o, "--refclk") == 0) { refclk = x; ok = *x && strlen(x) <= 64; }
        else if (strcmp(o, "--video") == 0) ok = TEXT(v.codec, x) && (!strcmp(x, "jxs") || !strcmp(x, "raw") || !strcmp(x, "h264") || !strcmp(x, "h265"));
        else if (strcmp(o, "--kbit") == 0) ok = (v.kbit = atoi(x)) >= 100 && v.kbit <= 1000000;
        else if (strcmp(o, "--params") == 0) ok = read_params(x);
        else if (strcmp(o, "--encoder") == 0) { // its arguments, after their number
            int count = atoi(x);
            if ((ok = !encoder && count > 0 && count < argc - i - 1)) {
                encoder = calloc((size_t)count + 1, sizeof *encoder);
                if (!encoder) return 1;
                for (int k = 0; k < count; k++) encoder[k] = argv[++i];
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
        else if (strcmp(o, "--video-group") == 0) ok = group(x, &v.to);
        else if (strcmp(o, "--video-source") == 0) ok = inet_pton(AF_INET, x, &v.source) == 1;
        else if (strcmp(o, "--video-pt") == 0) ok = (v.pt = atoi(x)) >= 96 && v.pt < 128;
        else if (strcmp(o, "--audio-pt") == 0) ok = (a.pt = atoi(x)) >= 96 && a.pt < 128;
        else if (strcmp(o, "--audio") == 0) { a.bits = !strcmp(x, "L24") ? 24 : !strcmp(x, "L16") ? 16 : 0; ok = a.bits; }
        else if (strcmp(o, "--channels") == 0) ok = (a.channels = atoi(x)) >= 1 && a.channels <= 64;
        else if (strcmp(o, "--ptime") == 0) ok = (a.ptime_us = atoi(x)) == 1000 || a.ptime_us == 125;
        else if (strcmp(o, "--order") == 0) ok = TEXT(a.order, x);
        else if (strcmp(o, "--video-key") == 0 || strcmp(o, "--audio-key") == 0) {
            pep_t **to = o[2] == 'v' ? &v.pep : &a.pep;
            if (!(*to = pep_open(x, strcmp(cmd, "send") == 0))) return 1;
            ok = true;
        }
        else if (strcmp(o, "--audio-group") == 0) ok = group(x, &a.to);
        else if (strcmp(o, "--audio-source") == 0) ok = inet_pton(AF_INET, x, &a.source) == 1;
        if (!ok) return usage(o);
    }
    bool rgb = !strcmp(v.sampling, "RGB");
    v.depth = rgb || !strcmp(v.sampling, "YCbCr-4:2:0") ? 8 : 10;
    video_t *video = *v.codec ? &v : NULL;
    audio_t *audio = a.bits ? &a : NULL;
    if (!n.ifaddr.s_addr) return usage("--if");
    if (!video && !audio) return usage("--video or --audio");
    if (video && (!v.w || !v.rn || !v.to.sin_port)) return usage("--size, --rate or --video-group");
    if (video && !strcmp(cmd, "send") && rgb != !strcmp(v.input, "gbrp")) return usage("--in for this --sampling");
    if (video && !strcmp(cmd, "send") && is_coded(video) && (!encoder || !v.kbit || strcmp(v.input, "yuv420p"))) return usage("--encoder, --kbit or --in");
    if (video && !is_coded(video) && !strcmp(v.sampling, "YCbCr-4:2:0")) return usage("--sampling");
    if (video && !strcmp(v.codec, "jxs") && !jxs_available()) { complain("built without JPEG XS"); return 1; }
    if (audio && (!a.to.sin_port || (int64_t)a.channels * a.bits / 8 * 48 * a.ptime_us / 1000 > (a.pep ? 1440 - PEP_HEADER : 1440))) return usage("--audio-group, or too many channels");
    if (!clock_open(phc)) return 1;
    info_clock(refclk, NULL);
    if (strcmp(cmd, "send") == 0 && i < argc) return run_send(&n, video, audio, argv + i, encoder);
    if (strcmp(cmd, "receive") == 0 && i < argc) return run_receive(&n, video, audio, params, params_len, argc - i, argv + i);
    if (strcmp(cmd, "probe") == 0) return run_probe(&n, video, audio);
    return usage("command");
}
