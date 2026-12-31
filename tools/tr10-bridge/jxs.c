// JPEG XS with SVT-JPEG-XS, in the configuration of VSF TR-08 section 8.1:
// profile High444.12, 5 horizontal and 2 vertical wavelet levels, uniform
// quantizer, constant bit rate; 4:2:2 with 10 bit or RGB with 8 bit.
#define _GNU_SOURCE
#include "bridge.h"
#include <stdlib.h>
#include <string.h>

size_t input_size(const video_t *v) {
    size_t p = (size_t)v->w * v->h;
    if (strcmp(v->input, "yuv420p") == 0) return p * 3 / 2;
    if (strcmp(v->input, "yuv422p") == 0) return p * 2;
    if (strcmp(v->input, "yuv422p10le") == 0) return p * 4;
    return p * 3; // gbrp
}

void to_422p10(const uint8_t *in, const video_t *v, uint16_t *restrict y, uint16_t *restrict cb, uint16_t *restrict cr) {
    size_t w = (size_t)v->w, h = (size_t)v->h, p = w * h;
    if (strcmp(v->input, "yuv422p10le") == 0) {
        memcpy(y, in, p * 2);
        memcpy(cb, in + p * 2, p);
        memcpy(cr, in + p * 3, p);
        return;
    }
    for (size_t i = 0; i < p; i++) y[i] = (uint16_t)(in[i] << 2);
    if (strcmp(v->input, "yuv422p") == 0) {
        for (size_t i = 0; i < p / 2; i++) cb[i] = (uint16_t)(in[p + i] << 2);
        for (size_t i = 0; i < p / 2; i++) cr[i] = (uint16_t)(in[p + p / 2 + i] << 2);
        return;
    }
    // The colour lines of 4:2:0 lie between two picture lines: each picture
    // line takes three parts of the nearer and one of the other. Four parts
    // of 8 bit are exactly 10 bit.
    size_t cw = w / 2, ch = h / 2;
    for (int plane = 0; plane < 2; plane++) {
        const uint8_t *c = in + p + (size_t)plane * cw * ch;
        uint16_t *restrict out = plane ? cr : cb;
        for (size_t line = 0; line < h; line++) {
            size_t near = line / 2, far = line % 2 ? (near + 1 < ch ? near + 1 : near) : (near ? near - 1 : 0);
            const uint8_t *a = c + near * cw, *b = c + far * cw;
            uint16_t *restrict o = out + line * cw;
            for (size_t x = 0; x < cw; x++) o[x] = (uint16_t)(3 * a[x] + b[x]);
        }
    }
}

static int colour_code(const char *name, int which) {
    static const struct { const char *name; int primaries, transfer, matrix; } codes[] = {
        {"BT601", 6, 6, 6}, {"BT709", 1, 1, 1}, {"BT2020", 9, 14, 9}, {"BT2100", 9, 16, 9}, {NULL, 2, 2, 2}};
    int i = 0;
    while (codes[i].name && strcmp(codes[i].name, name)) i++;
    return which == 0 ? codes[i].primaries : which == 1 ? codes[i].transfer : codes[i].matrix;
}

// Video support box with video information and profile, then the colour
// specification box (ISO/IEC 21122-3; RFC 9134 section 3.3).
size_t jxs_boxes(uint8_t *b, const video_t *v, size_t codestream, uint16_t ppih, uint16_t plev) {
    bool rgb = strcmp(v->sampling, "RGB") == 0;
    memset(b, 0, JXS_BOXES);
    put32(b, 42);
    memcpy(b + 4, "jpvs", 4);
    put32(b + 8, 22);
    memcpy(b + 12, "jpvi", 4);
    int64_t bits = (int64_t)codestream * 8 * (v->interlaced ? 2 : 1);
    put32(b + 16, (uint32_t)((muldiv(bits, v->rn, v->rd) + 999999) / 1000000)); // Mbit/s, rounded up
    bool ntsc = v->rd == 1001;
    put32(b + 20, (uint32_t)(ntsc ? 2 : 1) << 24 | (uint32_t)(ntsc ? (v->rn + 500) / 1000 : v->rn / v->rd));
    put16(b + 24, 0x8000 | (uint32_t)(v->depth - 1) << 4 | (rgb ? 2 : 0));
    b[29] = 1; // time code, see jxs_timecode
    put32(b + 30, 12);
    memcpy(b + 34, "jxpl", 4);
    put16(b + 38, ppih);
    put16(b + 40, plev);
    put32(b + 42, 18);
    memcpy(b + 46, "colr", 4);
    b[50] = 5; // coded colour (CICP)
    int transfer = colour_code(v->colorimetry, 1);
    if (strcmp(v->tcs, "PQ") == 0) transfer = 16;
    if (strcmp(v->tcs, "HLG") == 0) transfer = 18;
    put16(b + 53, (uint32_t)colour_code(v->colorimetry, 0));
    put16(b + 55, (uint32_t)transfer);
    put16(b + 57, rgb ? 0 : (uint32_t)colour_code(v->colorimetry, 2));
    b[59] = strcmp(v->range, "FULL") == 0 ? 0x80 : 0;
    return JXS_BOXES;
}

void jxs_timecode(uint8_t *b, int64_t tai, const video_t *v) {
    int64_t s = tai / SEC % 86400;
    b[26] = (uint8_t)(s / 3600);
    b[27] = (uint8_t)(s / 60 % 60);
    b[28] = (uint8_t)(s % 60);
    b[29] = (uint8_t)(1 + muldiv(tai % SEC, v->rn, SEC * v->rd));
}

const uint8_t *jxs_codestream(const uint8_t *b, size_t n, size_t *len) {
    size_t at = 0;
    while (at + 8 <= n) {
        if (b[at] == 0xff && b[at + 1] == 0x10) {
            *len = n - at;
            return b + at;
        }
        size_t size = get32(b + at);
        if (size < 8 || size > n - at) return NULL;
        at += size;
    }
    return NULL;
}

#ifdef HAVE_JXS
#include <SvtJpegxsDec.h>
#include <SvtJpegxsEnc.h>

bool jxs_available(void) { return true; }

struct jxs_encoder {
    svt_jpeg_xs_encoder_api_t api;
    video_t v;
    bool rgb;
    uint32_t bytes;
    uint16_t ppih, plev;
    uint16_t *planes[3];
};

static bool pih(const uint8_t *b, size_t n, uint16_t *ppih, uint16_t *plev) {
    // SOC, CAP segment, PIH segment: marker, length, Lcod, Ppih, Plev.
    if (n < 6 || get16(b) != 0xff10 || get16(b + 2) != 0xff50) return false;
    size_t at = 4 + get16(b + 4);
    if (at + 12 > n || get16(b + at) != 0xff12) return false;
    *ppih = (uint16_t)get16(b + at + 8);
    *plev = (uint16_t)get16(b + at + 10);
    return true;
}

jxs_encoder *jxs_encoder_open(const video_t *v, int threads) {
    jxs_encoder *e = calloc(1, sizeof *e);
    if (!e) return NULL;
    e->v = *v;
    e->rgb = strcmp(v->sampling, "RGB") == 0;
    if (svt_jpeg_xs_encoder_load_default_parameters(SVT_JPEGXS_API_VER_MAJOR, SVT_JPEGXS_API_VER_MINOR, &e->api)) goto fail;
    e->api.source_width = (uint32_t)v->w;
    e->api.source_height = (uint32_t)v->h;
    e->api.input_bit_depth = (uint8_t)v->depth;
    e->api.colour_format = e->rgb ? COLOUR_FORMAT_PLANAR_RGB : COLOUR_FORMAT_PLANAR_YUV422;
    e->api.bpp_numerator = (uint32_t)(v->bpp * 1000 + 0.5);
    e->api.bpp_denominator = 1000;
    e->api.ndecomp_h = 5;
    e->api.ndecomp_v = 2;
    e->api.quantization = 1;
    e->api.slice_height = 16;
    e->api.coding_raw_disable = 1;
    e->api.enable_color_transform = e->rgb;
    e->api.threads_num = (uint32_t)threads;
    e->api.fps_numerator = (uint32_t)v->rn;
    e->api.fps_denominator = (uint32_t)v->rd;
    e->api.verbose = VERBOSE_ERRORS;
    svt_jpeg_xs_image_config_t c;
    if (svt_jpeg_xs_encoder_get_image_config(SVT_JPEGXS_API_VER_MAJOR, SVT_JPEGXS_API_VER_MINOR, &e->api, &c, &e->bytes) ||
        svt_jpeg_xs_encoder_init(SVT_JPEGXS_API_VER_MAJOR, SVT_JPEGXS_API_VER_MINOR, &e->api)) goto fail;
    size_t p = (size_t)v->w * v->h;
    if (!e->rgb) {
        // One block, aligned for the vector instructions.
        if (posix_memalign((void **)&e->planes[0], 64, p * 4)) goto fail;
        e->planes[1] = e->planes[0] + p;
        e->planes[2] = e->planes[1] + p / 2;
    }
    // A first grey picture tells the profile and level that the encoder writes.
    uint8_t *grey = calloc(1, input_size(v)), *out = malloc(e->bytes);
    size_t n = grey && out ? jxs_encode(e, grey, out, e->bytes) : 0;
    bool ok = n && pih(out, n, &e->ppih, &e->plev);
    free(grey);
    free(out);
    if (ok) return e;
fail:
    complain("the JPEG XS encoder refuses %dx%d", v->w, v->h);
    return NULL; // the program ends now
}

void jxs_encoder_info(const jxs_encoder *e, size_t *bytes, uint16_t *ppih, uint16_t *plev) {
    *bytes = e->bytes;
    *ppih = e->ppih;
    *plev = e->plev;
}

size_t jxs_encode(jxs_encoder *e, const uint8_t *picture, uint8_t *out, size_t cap) {
    size_t w = (size_t)e->v.w, p = w * e->v.h;
    svt_jpeg_xs_frame_t f = {0}, done = {0};
    if (e->rgb) {
        for (int c = 0; c < 3; c++) { // FFmpeg's gbrp to R G B
            f.image.data_yuv[c] = (void *)(picture + p * (c == 0 ? 2 : c == 1 ? 0 : 1));
            f.image.stride[c] = (uint32_t)w;
            f.image.alloc_size[c] = (uint32_t)p;
        }
    } else {
        to_422p10(picture, &e->v, e->planes[0], e->planes[1], e->planes[2]);
        for (int c = 0; c < 3; c++) {
            f.image.data_yuv[c] = e->planes[c];
            f.image.stride[c] = (uint32_t)(c ? w / 2 : w);
            f.image.alloc_size[c] = (uint32_t)(c ? p : p * 2);
        }
    }
    f.bitstream.buffer = out;
    f.bitstream.allocation_size = (uint32_t)cap;
    if (svt_jpeg_xs_encoder_send_picture(&e->api, &f, 1)) return 0;
    if (svt_jpeg_xs_encoder_get_packet(&e->api, &done, 1)) return 0;
    return done.bitstream.used_size;
}

struct jxs_decoder {
    svt_jpeg_xs_decoder_api_t api;
    svt_jpeg_xs_image_config_t c;
    uint8_t *planes[3];
    bool rgb;
};

static bool look(const svt_jpeg_xs_image_config_t *c, jxs_info *i) {
    const char *f = c->format == COLOUR_FORMAT_PLANAR_YUV422 ? "422"
                  : c->format == COLOUR_FORMAT_PLANAR_YUV444 || c->format == COLOUR_FORMAT_PLANAR_RGB ? "444"
                  : c->format == COLOUR_FORMAT_PLANAR_YUV420 ? "420" : "";
    *i = (jxs_info){.w = (int)c->width, .h = (int)c->height, .depth = c->bit_depth};
    strcpy(i->format, f);
    return *f && c->width >= 16 && c->height >= 8 && c->width <= 8192 && c->height <= 8192;
}

bool jxs_look(const uint8_t *b, size_t n, jxs_info *i) {
    svt_jpeg_xs_image_config_t c;
    uint32_t size;
    return !svt_jpeg_xs_decoder_get_single_frame_size_with_proxy(b, n, &c, &size, 1, proxy_mode_full) && look(&c, i);
}

jxs_decoder *jxs_decoder_open(const uint8_t *b, size_t n, int threads) {
    jxs_info i;
    if (!jxs_look(b, n, &i)) return NULL; // sizes are checked before anything is allocated
    jxs_decoder *d = calloc(1, sizeof *d);
    if (!d) return NULL;
    d->api.use_cpu_flags = CPU_FLAGS_ALL;
    d->api.threads_num = (uint32_t)threads;
    if (svt_jpeg_xs_decoder_init(SVT_JPEGXS_API_VER_MAJOR, SVT_JPEGXS_API_VER_MINOR, &d->api, b, n, &d->c)) {
        free(d);
        return NULL;
    }
    d->rgb = strcmp(i.format, "444") == 0;
    for (int k = 0; k < 3; k++) {
        if (posix_memalign((void **)&d->planes[k], 64, d->c.components[k].byte_size + 64)) {
            jxs_decoder_close(d);
            return NULL;
        }
    }
    return d;
}

bool jxs_decode(jxs_decoder *d, const uint8_t *b, size_t n, uint8_t *out, int first_line, int line_step) {
    svt_jpeg_xs_frame_t f = {0}, done = {0};
    svt_jpeg_xs_image_config_t c; // out has room for the size the decoder was opened with, times line_step
    uint32_t size;
    if (svt_jpeg_xs_decoder_get_single_frame_size_with_proxy(b, n, &c, &size, 1, proxy_mode_full) ||
        c.width != d->c.width || c.height != d->c.height || c.format != d->c.format || c.bit_depth != d->c.bit_depth) return false;
    for (int k = 0; k < 3; k++) {
        f.image.data_yuv[k] = d->planes[k];
        f.image.stride[k] = d->c.components[k].width;
        f.image.alloc_size[k] = d->c.components[k].byte_size;
    }
    f.bitstream.buffer = (uint8_t *)b;
    f.bitstream.used_size = f.bitstream.allocation_size = (uint32_t)n;
    if (svt_jpeg_xs_decoder_send_frame(&d->api, &f, 1)) return false;
    if (svt_jpeg_xs_decoder_get_frame(&d->api, &done, 1)) return false;
    static const int gbr[3] = {1, 2, 0};
    for (int k = 0; k < 3; k++) {
        int from = d->rgb ? gbr[k] : k;
        size_t row = (size_t)d->c.components[from].width * (d->c.bit_depth > 8 ? 2 : 1), lines = d->c.components[from].height;
        if (first_line == 0 && line_step == 1) {
            memcpy(out, d->planes[from], row * lines);
        } else {
            for (size_t y = 0; y < lines; y++)
                memcpy(out + (y * (size_t)line_step + (size_t)first_line) * row, d->planes[from] + y * row, row);
        }
        out += row * lines * (size_t)line_step;
    }
    return true;
}

void jxs_decoder_close(jxs_decoder *d) {
    if (!d) return;
    svt_jpeg_xs_decoder_close(&d->api);
    for (int k = 0; k < 3; k++) free(d->planes[k]);
    free(d);
}
#else
bool jxs_available(void) { return false; }
jxs_encoder *jxs_encoder_open(const video_t *v, int threads) { (void)v; (void)threads; complain("this tr10-bridge was built without JPEG XS"); return NULL; }
void jxs_encoder_info(const jxs_encoder *e, size_t *b, uint16_t *p, uint16_t *l) { (void)e; *b = 0; *p = *l = 0; }
size_t jxs_encode(jxs_encoder *e, const uint8_t *p, uint8_t *o, size_t c) { (void)e; (void)p; (void)o; (void)c; return 0; }
bool jxs_look(const uint8_t *b, size_t n, jxs_info *i) { (void)b; (void)n; (void)i; return false; }
jxs_decoder *jxs_decoder_open(const uint8_t *b, size_t n, int t) { (void)b; (void)n; (void)t; return NULL; }
bool jxs_decode(jxs_decoder *d, const uint8_t *b, size_t n, uint8_t *o, int f, int s) { (void)d; (void)b; (void)n; (void)o; (void)f; (void)s; return false; }
void jxs_decoder_close(jxs_decoder *d) { (void)d; }
#endif
