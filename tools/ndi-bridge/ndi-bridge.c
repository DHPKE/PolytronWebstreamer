// ndi-bridge: connects the stream server with NDI, in both directions.
//
//   ndi-bridge check                prints the NDI version and the helper's own, or why NDI cannot be used
//   ndi-bridge list [SECONDS]       prints the NDI sources on the network, one per line
//   ndi-bridge probe SOURCE         prints the picture and sound of a source as JSON
//   ndi-bridge send --name NAME [--groups G] [--on-demand] -- ffmpeg ARGS...
//   ndi-bridge receive --source SOURCE [--audio] -- ffmpeg ARGS...
//
// send: FFmpeg must write the picture as YUV4MPEG 4:2:2 to pipe:3 and, if the
// channel has sound, f32le 48 kHz stereo to pipe:4. The picture is repacked
// to UYVY, the sound to planar float, and both are sent as the NDI source
// NAME. With --on-demand the source is always offered, but FFmpeg runs only
// while a receiver is connected, and up to 30 seconds longer. "receivers N"
// goes to the standard output when N changes and at least every 5 seconds, so
// the server also notices when this program hangs.
//
// receive: the argument @NDI_INPUT@ in ARGS is replaced by FFmpeg inputs
// that read the source's picture (raw UYVY, or BGRA when it has an alpha
// channel) from pipe:5 and, with --audio, its sound (f32le) from pipe:6.
// Frames are placed by the source's timestamps: a missing picture repeats
// the previous one and missing sound becomes silence, so FFmpeg, which only
// counts frames and samples, keeps picture and sound in step. When the
// source changes its format or stops sending, ndi-bridge ends and is started
// again by the server.
//
// The NDI library is loaded when the program starts (libndi.so.6, or the
// folder in NDI_RUNTIME_DIR_V6). Build it with the NDI SDK's include folder;
// it does not link against NDI, so it also runs, and says so, where NDI is
// not installed. FFmpeg ends with ndi-bridge, and ndi-bridge ends with
// FFmpeg's exit code.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <Processing.NDI.Lib.h>

static struct {
    bool (*initialize)(void);
    const char *(*version)(void);
    NDIlib_send_instance_t (*send_create)(const NDIlib_send_create_t *);
    void (*send_destroy)(NDIlib_send_instance_t);
    void (*send_send_video_v2)(NDIlib_send_instance_t, const NDIlib_video_frame_v2_t *);
    void (*send_send_audio_v3)(NDIlib_send_instance_t, const NDIlib_audio_frame_v3_t *);
    int (*send_get_no_connections)(NDIlib_send_instance_t, uint32_t);
    NDIlib_find_instance_t (*find_create_v2)(const NDIlib_find_create_t *);
    void (*find_destroy)(NDIlib_find_instance_t);
    bool (*find_wait_for_sources)(NDIlib_find_instance_t, uint32_t);
    const NDIlib_source_t *(*find_get_current_sources)(NDIlib_find_instance_t, uint32_t *);
    NDIlib_recv_instance_t (*recv_create_v3)(const NDIlib_recv_create_v3_t *);
    void (*recv_destroy)(NDIlib_recv_instance_t);
    NDIlib_frame_type_e (*recv_capture_v3)(NDIlib_recv_instance_t, NDIlib_video_frame_v2_t *,
                                           NDIlib_audio_frame_v3_t *, NDIlib_metadata_frame_t *, uint32_t);
    void (*recv_free_video_v2)(NDIlib_recv_instance_t, const NDIlib_video_frame_v2_t *);
    void (*recv_free_audio_v3)(NDIlib_recv_instance_t, const NDIlib_audio_frame_v3_t *);
} ndi;

// The server asks for it: 2 knows --on-demand and reports its receivers.
#define BRIDGE_VERSION 3

static pid_t child;
static volatile sig_atomic_t child_done;
static volatile bool stopping;

// A side that gives up stops FFmpeg, which would otherwise wait on its pipe.
static void stop_ffmpeg(void) {
    stopping = true;
    if (child > 0 && !child_done) kill(child, SIGTERM);
}

static bool load_ndi(void) {
    const char *dir = getenv("NDI_RUNTIME_DIR_V6");
    char path[4096];
    void *lib = NULL;
    if (dir && *dir) {
        snprintf(path, sizeof path, "%s/libndi.so.6", dir);
        lib = dlopen(path, RTLD_LOCAL | RTLD_NOW);
    }
    if (!lib) lib = dlopen("libndi.so.6", RTLD_LOCAL | RTLD_NOW);
    if (!lib) {
        fprintf(stderr, "the NDI runtime (libndi.so.6) is not installed: %s\n", dlerror());
        return false;
    }
#define SYM(field, name) if (!(*(void **)&ndi.field = dlsym(lib, name))) { fprintf(stderr, "the NDI runtime lacks %s\n", name); return false; }
    SYM(initialize, "NDIlib_initialize")
    SYM(version, "NDIlib_version")
    SYM(send_create, "NDIlib_send_create")
    SYM(send_destroy, "NDIlib_send_destroy")
    SYM(send_send_video_v2, "NDIlib_send_send_video_v2")
    SYM(send_send_audio_v3, "NDIlib_send_send_audio_v3")
    SYM(send_get_no_connections, "NDIlib_send_get_no_connections")
    SYM(find_create_v2, "NDIlib_find_create_v2")
    SYM(find_destroy, "NDIlib_find_destroy")
    SYM(find_wait_for_sources, "NDIlib_find_wait_for_sources")
    SYM(find_get_current_sources, "NDIlib_find_get_current_sources")
    SYM(recv_create_v3, "NDIlib_recv_create_v3")
    SYM(recv_destroy, "NDIlib_recv_destroy")
    SYM(recv_capture_v3, "NDIlib_recv_capture_v3")
    SYM(recv_free_video_v2, "NDIlib_recv_free_video_v2")
    SYM(recv_free_audio_v3, "NDIlib_recv_free_audio_v3")
#undef SYM
    if (!ndi.initialize()) {
        fprintf(stderr, "NDI cannot run on this processor\n");
        return false;
    }
    return true;
}

static double now(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return t.tv_sec + t.tv_nsec / 1e9;
}

static bool read_full(int fd, void *buf, size_t n) {
    uint8_t *p = buf;
    while (n > 0) {
        ssize_t r = read(fd, p, n);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return false;
        p += r;
        n -= (size_t)r;
    }
    return true;
}

static bool write_full(int fd, const void *buf, size_t n) {
    const uint8_t *p = buf;
    while (n > 0) {
        ssize_t r = write(fd, p, n);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return false;
        p += r;
        n -= (size_t)r;
    }
    return true;
}

static bool read_line(int fd, char *buf, size_t size) {
    size_t n = 0;
    while (n + 1 < size) {
        if (!read_full(fd, buf + n, 1)) return false;
        if (buf[n] == '\n') { buf[n] = 0; return true; }
        n++;
    }
    return false;
}

// Starts FFmpeg with two pipes: on its descriptors 3 and 4 when it writes, on
// 5 and 6 when it reads (to_child), so that it can do both, for tr10-bridge. ours receives this side's ends. The pipes would get
// descriptors 3 to 6 themselves, so they are moved above 10 first; and this
// side keeps the moved descriptors, because the NDI library may hold 3 or 4.
static bool start_ffmpeg(char **argv, bool to_child, int ours[2]) {
    int p[2][2];
    for (int k = 0; k < 2; k++) {
        int raw[2];
        if (pipe(raw)) { perror("ndi-bridge: pipe"); return false; }
        for (int e = 0; e < 2; e++) {
            p[k][e] = fcntl(raw[e], F_DUPFD_CLOEXEC, 10);
            close(raw[e]);
            if (p[k][e] < 0) { perror("ndi-bridge: fcntl"); return false; }
        }
    }
    // Bigger pipes even out FFmpeg's pace; 1 MB is the usual limit for normal users.
    for (int k = 0; k < 2; k++) fcntl(p[k][0], F_SETPIPE_SZ, 1 << 20);
    int theirs = to_child ? 0 : 1, mine = to_child ? 1 : 0;
    child = fork();
    if (child < 0) { perror("ndi-bridge: fork"); return false; }
    if (child == 0) {
        prctl(PR_SET_PDEATHSIG, SIGKILL); // FFmpeg ends with ndi-bridge
        // dup2 clears close-on-exec on these; the moved ends close on exec.
        dup2(p[0][theirs], to_child ? 5 : 3);
        dup2(p[1][theirs], to_child ? 6 : 4);
        execvp(argv[0], argv);
        perror("ndi-bridge: cannot start FFmpeg");
        _exit(127);
    }
    for (int k = 0; k < 2; k++) {
        close(p[k][theirs]);
        ours[k] = p[k][mine];
    }
    return true;
}

static int wait_ffmpeg(void) {
    int status = 0;
    while (waitpid(child, &status, 0) < 0 && errno == EINTR) {}
    child_done = 1;
    stopping = true;
    return WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
}

// ---- send ----

static NDIlib_send_instance_t sender;
static int64_t pictures; // sent so far, counted by the picture thread

// Picture: YUV4MPEG. 4:2:0 planes are already NDI's I420 layout and go out as
// they are; 4:2:2 planes are repacked to UYVY.
static void *send_video(void *arg) {
    int fd = *(int *)arg;
    char head[512] = "";
    if (!read_line(fd, head, sizeof head) || strncmp(head, "YUV4MPEG2 ", 10) != 0) {
        if (!stopping && head[0]) fprintf(stderr, "ndi-bridge: the picture is not YUV4MPEG\n");
        stop_ffmpeg();
        return NULL;
    }
    int w = 0, h = 0, fn = 25, fd_ = 1, an = 0, ad = 0;
    char chroma[16] = "420jpeg";
    for (char *t = strtok(head + 10, " "); t; t = strtok(NULL, " ")) {
        switch (t[0]) {
        case 'W': w = atoi(t + 1); break;
        case 'H': h = atoi(t + 1); break;
        case 'F': sscanf(t + 1, "%d:%d", &fn, &fd_); break;
        case 'A': sscanf(t + 1, "%d:%d", &an, &ad); break;
        case 'C': snprintf(chroma, sizeof chroma, "%s", t + 1); break;
        }
    }
    bool i420 = strncmp(chroma, "420", 3) == 0;
    if (w <= 0 || h <= 0 || w % 2 || (i420 && h % 2) || (!i420 && strncmp(chroma, "422", 3) != 0)) {
        fprintf(stderr, "ndi-bridge: need 4:2:0 or 4:2:2 YUV4MPEG with an even size, got %dx%d C%s\n", w, h, chroma);
        stop_ffmpeg();
        return NULL;
    }
    size_t ysize = (size_t)w * h, csize = i420 ? (size_t)(w / 2) * (h / 2) : (size_t)(w / 2) * h;
    uint8_t *planes = malloc(ysize + 2 * csize), *uyvy = i420 ? NULL : malloc(ysize * 2);
    if (!planes || (!i420 && !uyvy)) { stop_ffmpeg(); return NULL; }
    float aspect = (an > 0 && ad > 0) ? (float)w * an / ((float)h * ad) : (float)w / h;
    char frame[256];
    while (read_line(fd, frame, sizeof frame) && strncmp(frame, "FRAME", 5) == 0) {
        if (!read_full(fd, planes, ysize + 2 * csize)) break;
        __atomic_add_fetch(&pictures, 1, __ATOMIC_RELAXED);
        if (i420) {
            NDIlib_video_frame_v2_t f = {
                .xres = w, .yres = h, .FourCC = NDIlib_FourCC_video_type_I420,
                .frame_rate_N = fn, .frame_rate_D = fd_, .picture_aspect_ratio = aspect,
                .frame_format_type = NDIlib_frame_format_type_progressive,
                .timecode = NDIlib_send_timecode_synthesize, .p_data = planes, .line_stride_in_bytes = w,
            };
            ndi.send_send_video_v2(sender, &f);
            continue;
        }
        const uint8_t *Y = planes, *U = planes + ysize, *V = planes + ysize + csize;
        for (int y = 0; y < h; y++) {
            const uint8_t *yr = Y + (size_t)y * w, *ur = U + (size_t)y * (w / 2), *vr = V + (size_t)y * (w / 2);
            uint8_t *o = uyvy + (size_t)y * w * 2;
            for (int x = 0; x < w / 2; x++) {
                o[4 * x] = ur[x];
                o[4 * x + 1] = yr[2 * x];
                o[4 * x + 2] = vr[x];
                o[4 * x + 3] = yr[2 * x + 1];
            }
        }
        NDIlib_video_frame_v2_t f = {
            .xres = w, .yres = h, .FourCC = NDIlib_FourCC_video_type_UYVY,
            .frame_rate_N = fn, .frame_rate_D = fd_, .picture_aspect_ratio = aspect,
            .frame_format_type = NDIlib_frame_format_type_progressive,
            .timecode = NDIlib_send_timecode_synthesize, .p_data = uyvy, .line_stride_in_bytes = w * 2,
        };
        ndi.send_send_video_v2(sender, &f);
    }
    free(planes);
    free(uyvy);
    stop_ffmpeg();
    return NULL;
}

// Sound: interleaved float stereo in 20 ms pieces, sent as planar float.
// A channel without sound never writes here; the reader then waits for FFmpeg to end.
static void *send_audio(void *arg) {
    int fd = *(int *)arg;
    enum { rate = 48000, channels = 2, samples = 960 };
    static float in[samples * channels], out[samples * channels];
    while (read_full(fd, in, sizeof in)) {
        for (int i = 0; i < samples; i++)
            for (int c = 0; c < channels; c++) out[c * samples + i] = in[i * channels + c];
        NDIlib_audio_frame_v3_t f = {
            .sample_rate = rate, .no_channels = channels, .no_samples = samples,
            .timecode = NDIlib_send_timecode_synthesize, .FourCC = NDIlib_FourCC_audio_type_FLTP,
            .p_data = (uint8_t *)out, .channel_stride_in_bytes = samples * (int)sizeof(float),
        };
        ndi.send_send_audio_v3(sender, &f);
    }
    return NULL;
}

// Receivers connected now; waits up to wait_ms for the first one.
static int receivers(uint32_t wait_ms) {
    static int last = -1;
    static double told;
    int n = ndi.send_get_no_connections(sender, wait_ms);
    if (n != last || now() - told >= 5) {
        printf("receivers %d\n", n);
        fflush(stdout);
        last = n;
        told = now();
    }
    return n;
}

enum { LINGER = 30, STALL = 15 }; // seconds

// Waits for FFmpeg to end and ends it when nobody receives any more (then
// *idle is set) or when it stops delivering pictures.
static int watch_ffmpeg(bool on_demand, bool *idle) {
    double alone = 0, fresh = now() + STALL, asked = 0; // starting takes longer
    int64_t seen = __atomic_load_n(&pictures, __ATOMIC_RELAXED);
    bool stalled = false;
    int status = 0;
    for (;;) {
        pid_t r = waitpid(child, &status, WNOHANG);
        if (r == child || (r < 0 && errno != EINTR)) break;
        usleep(200000);
        double t = now();
        int64_t n = __atomic_load_n(&pictures, __ATOMIC_RELAXED);
        if (n != seen) { seen = n; if (t > fresh) fresh = t; }
        if (receivers(0) > 0) alone = 0;
        else if (!alone) alone = t;
        if (!stopping && t - fresh > STALL) {
            fprintf(stderr, "ndi-bridge: no new picture for %d seconds\n", STALL);
            stalled = true;
            stop_ffmpeg();
        }
        if (!stopping && on_demand && alone && t - alone > LINGER) {
            *idle = true;
            stop_ffmpeg();
        }
        // An FFmpeg that hangs, or waits on a pipe nobody reads, ignores the polite way.
        if (stopping && !asked) asked = t;
        if (asked && t - asked > 2) kill(child, SIGKILL); // before the server does it to this program
    }
    child_done = 1;
    stopping = true;
    if (stalled) return 1;
    return WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
}

static int run_send(const char *name, const char *groups, bool on_demand, char **ffmpeg) {
    if (!load_ndi()) return 1;
    NDIlib_send_create_t opts = {.p_ndi_name = name, .p_groups = groups, .clock_video = false, .clock_audio = false};
    sender = ndi.send_create(&opts);
    if (!sender) { fprintf(stderr, "ndi-bridge: NDI could not create the source %s\n", name); return 1; }
    int code = 0;
    for (bool idle = true; idle;) {
        while (receivers(on_demand ? 500 : 0) == 0 && on_demand) {}
        idle = false;
        child_done = 0;
        stopping = false;
        int fds[2];
        if (!start_ffmpeg(ffmpeg, false, fds)) { code = 1; break; }
        pthread_t vt, at;
        if (pthread_create(&vt, NULL, send_video, &fds[0]) || pthread_create(&at, NULL, send_audio, &fds[1])) {
            fprintf(stderr, "ndi-bridge: cannot start a thread\n");
            return 1; // FFmpeg ends with this program
        }
        code = watch_ffmpeg(on_demand, &idle);
        pthread_join(vt, NULL); // both see the end of their pipe now
        pthread_join(at, NULL);
        close(fds[0]);
        close(fds[1]);
    }
    ndi.send_destroy(sender);
    return code;
}

// ---- receive ----

static NDIlib_recv_instance_t open_source(const char *name) {
    NDIlib_source_t src = {.p_ndi_name = name};
    NDIlib_recv_create_v3_t opts = {
        .source_to_connect_to = src, .color_format = NDIlib_recv_color_format_UYVY_BGRA,
        .bandwidth = NDIlib_recv_bandwidth_highest, .allow_video_fields = false, .p_ndi_recv_name = "Stream server",
    };
    NDIlib_recv_instance_t r = ndi.recv_create_v3(&opts);
    if (!r) fprintf(stderr, "NDI could not open the source %s\n", name);
    return r;
}

// When a frame was made, in 100 ns units of the sender's clock.
static int64_t frame_time(int64_t timestamp, int64_t timecode) {
    return timestamp != NDIlib_recv_timestamp_undefined ? timestamp : timecode;
}

typedef struct {
    int w, h, n, d;
    bool alpha, interlaced;
} picture_t;

static bool picture_of(const NDIlib_video_frame_v2_t *v, picture_t *p) {
    if (v->FourCC != NDIlib_FourCC_video_type_UYVY && v->FourCC != NDIlib_FourCC_video_type_BGRA &&
        v->FourCC != NDIlib_FourCC_video_type_BGRX) {
        fprintf(stderr, "the NDI picture has an unexpected format\n");
        return false;
    }
    *p = (picture_t){
        .w = v->xres, .h = v->yres, .n = v->frame_rate_N, .d = v->frame_rate_D,
        .alpha = v->FourCC != NDIlib_FourCC_video_type_UYVY,
        .interlaced = v->frame_format_type == NDIlib_frame_format_type_interleaved,
    };
    if (p->w <= 0 || p->h <= 0 || p->n <= 0 || p->d <= 0 || p->n / p->d > 1000) {
        fprintf(stderr, "the NDI picture has no size or frame rate\n");
        return false;
    }
    return true;
}

static bool same_picture(const picture_t *a, const picture_t *b) {
    return a->w == b->w && a->h == b->h && (int64_t)a->n * b->d == (int64_t)b->n * a->d && a->alpha == b->alpha;
}

static int run_probe(const char *name) {
    if (!load_ndi()) return 1;
    NDIlib_recv_instance_t r = open_source(name);
    if (!r) return 1;
    picture_t pic;
    bool got = false, sound = false;
    int rate = 0, channels = 0;
    double end = now() + 10;
    while (!got && now() < end) {
        NDIlib_video_frame_v2_t v;
        if (ndi.recv_capture_v3(r, &v, NULL, NULL, 500) == NDIlib_frame_type_video) {
            got = picture_of(&v, &pic);
            ndi.recv_free_video_v2(r, &v);
            if (!got) return 1;
        }
    }
    if (!got) {
        fprintf(stderr, "no signal from the NDI source within 10 seconds\n");
        return 1;
    }
    // Sound comes with the picture if the source has any.
    end = now() + 1.5;
    while (!sound && now() < end) {
        NDIlib_audio_frame_v3_t a;
        if (ndi.recv_capture_v3(r, NULL, &a, NULL, 200) == NDIlib_frame_type_audio) {
            sound = true;
            rate = a.sample_rate;
            channels = a.no_channels;
            ndi.recv_free_audio_v3(r, &a);
        }
    }
    printf("{\"width\":%d,\"height\":%d,\"rateN\":%d,\"rateD\":%d,\"interlaced\":%s,\"alpha\":%s,"
           "\"audio\":%s,\"sampleRate\":%d,\"channels\":%d}\n",
           pic.w, pic.h, pic.n, pic.d, pic.interlaced ? "true" : "false", pic.alpha ? "true" : "false",
           sound ? "true" : "false", rate, channels);
    ndi.recv_destroy(r);
    return 0;
}

static int run_list(double seconds) {
    if (!load_ndi()) return 1;
    NDIlib_find_create_t opts = {.show_local_sources = true};
    NDIlib_find_instance_t f = ndi.find_create_v2(&opts);
    if (!f) { fprintf(stderr, "NDI could not search for sources\n"); return 1; }
    // Wait until the list stops changing for a second, at most the given time,
    // but at least 2 s: a Discovery Server answers later than mDNS.
    double start = now(), end = start + seconds;
    while (now() < end && (ndi.find_wait_for_sources(f, 1000) || now() < start + 2)) {}
    uint32_t n = 0;
    const NDIlib_source_t *s = ndi.find_get_current_sources(f, &n);
    for (uint32_t i = 0; i < n; i++) printf("%s\n", s[i].p_ndi_name);
    ndi.find_destroy(f);
    return 0;
}

static struct {
    NDIlib_recv_instance_t r;
    picture_t pic;
    int vfd, afd;               // pipes to FFmpeg
    int rate, channels;         // of the sound pipe
    int64_t t0;                 // sender time of picture frame 0
    int64_t frames;             // picture frames written (read by the sound thread)
    int64_t writing;            // since when (ms) the picture thread waits for FFmpeg, 0: it does not
    int64_t samples;            // sound sample frames written, only by the sound thread
    float *zeros;               // one second of silence
} rx;

static bool write_picture(const NDIlib_video_frame_v2_t *v) {
    size_t row = (size_t)rx.pic.w * (rx.pic.alpha ? 4 : 2);
    if ((size_t)v->line_stride_in_bytes == row) return write_full(rx.vfd, v->p_data, row * rx.pic.h);
    for (int y = 0; y < rx.pic.h; y++)
        if (!write_full(rx.vfd, v->p_data + (size_t)y * v->line_stride_in_bytes, row)) return false;
    return true;
}

// Silence until the sound reaches sample frame 'to'.
static bool pad_sound(int64_t to) {
    while (rx.samples < to) {
        int64_t n = to - rx.samples;
        if (n > rx.rate) n = rx.rate;
        if (!write_full(rx.afd, rx.zeros, (size_t)n * rx.channels * sizeof(float))) return false;
        rx.samples += n;
    }
    return true;
}

static void *receive_video(void *arg) {
    NDIlib_video_frame_v2_t *first = arg, v = *first;
    uint8_t *last = NULL; // a copy of the previous frame, to repeat it
    size_t size = (size_t)rx.pic.w * rx.pic.h * (rx.pic.alpha ? 4 : 2);
    double quiet = now();
    bool have = true; // v holds a frame from the library
    // Gaps up to 10 seconds are filled in; a bigger jump of the sender's clock moves time 0.
    int64_t limit = 10 * (int64_t)rx.pic.n / rx.pic.d + 1;
    while (!stopping) {
        if (!have) {
            if (ndi.recv_capture_v3(rx.r, &v, NULL, NULL, 500) != NDIlib_frame_type_video) {
                if (now() - quiet > 5) {
                    fprintf(stderr, "the NDI source stopped sending\n");
                    break;
                }
                continue;
            }
            quiet = now();
            picture_t p;
            if (!picture_of(&v, &p) || !same_picture(&p, &rx.pic)) {
                fprintf(stderr, "the NDI picture changed to %dx%d at %d/%d, starting again\n", v.xres, v.yres, v.frame_rate_N, v.frame_rate_D);
                ndi.recv_free_video_v2(rx.r, &v);
                break;
            }
        }
        have = false;
        // Where this frame belongs, counted in frames from the first one.
        int64_t t0 = __atomic_load_n(&rx.t0, __ATOMIC_RELAXED);
        int64_t at = llround((double)(frame_time(v.timestamp, v.timecode) - t0) * rx.pic.n / (rx.pic.d * 1e7));
        if (at < rx.frames - limit || at > rx.frames + limit) {
            // The sender's clock jumped: continue from here, the sound too.
            __atomic_store_n(&rx.t0, t0 + (int64_t)((at - rx.frames) * 1e7 * rx.pic.d / rx.pic.n), __ATOMIC_RELAXED);
            at = rx.frames;
        }
        // Timestamps say when the sender handed a frame over, so they jitter:
        // within two frames the frame simply comes next.
        if (at >= rx.frames - 2 && at <= rx.frames + 2) at = rx.frames;
        bool ok = true;
        __atomic_store_n(&rx.writing, (int64_t)(now() * 1000), __ATOMIC_RELAXED);
        while (ok && last && rx.frames < at) {
            ok = write_full(rx.vfd, last, size);
            __atomic_store_n(&rx.frames, rx.frames + 1, __ATOMIC_RELAXED);
        }
        if (ok && at >= rx.frames) {
            ok = write_picture(&v);
            __atomic_store_n(&rx.frames, rx.frames + 1, __ATOMIC_RELAXED);
            if (ok) {
                if (!last) last = malloc(size);
                if (last) {
                    size_t row = size / rx.pic.h;
                    for (int y = 0; y < rx.pic.h; y++) memcpy(last + y * row, v.p_data + (size_t)y * v.line_stride_in_bytes, row);
                }
            }
        }
        __atomic_store_n(&rx.writing, 0, __ATOMIC_RELAXED);
        ndi.recv_free_video_v2(rx.r, &v);
        if (!ok) break;
    }
    free(last);
    stop_ffmpeg();
    close(rx.vfd); // FFmpeg may be waiting to read from it
    return NULL;
}

static void *receive_audio(void *arg) {
    (void)arg;
    float *buf = NULL;
    size_t cap = 0;
    bool debug = getenv("NDI_BRIDGE_DEBUG") != NULL;
    double next = now() + 1;
    int64_t padded = 0, skipped = 0, pieces = 0, last_at = 0, last_n = 0;
    while (!stopping) {
        NDIlib_audio_frame_v3_t a;
        if (ndi.recv_capture_v3(rx.r, NULL, &a, NULL, 100) != NDIlib_frame_type_audio) {
            // No sound: once it falls more than 200 ms behind the picture, fill in silence.
            int64_t due = (int64_t)((double)__atomic_load_n(&rx.frames, __ATOMIC_RELAXED) * rx.rate * rx.pic.d / rx.pic.n);
            // FFmpeg reads no picture before it has the first sound, so the
            // time the picture thread waits for it counts too.
            int64_t since = __atomic_load_n(&rx.writing, __ATOMIC_RELAXED);
            if (since) due += ((int64_t)(now() * 1000) - since) * rx.rate / 1000;
            if (rx.samples < due - rx.rate / 5 && !pad_sound(due - rx.rate / 10)) break;
            continue;
        }
        if (a.sample_rate != rx.rate || a.FourCC != NDIlib_FourCC_audio_type_FLTP) {
            fprintf(stderr, "the NDI sound changed to %d Hz, starting again\n", a.sample_rate);
            ndi.recv_free_audio_v3(rx.r, &a);
            break;
        }
        // Where this piece belongs, counted in sample frames from picture frame 0.
        int64_t at = llround((double)(frame_time(a.timestamp, a.timecode) - __atomic_load_n(&rx.t0, __ATOMIC_RELAXED)) * rx.rate / 1e7);
        int n = a.no_samples, skip = 0, ch = rx.channels;
        if (debug) {
            int64_t before = rx.samples, tol = rx.rate * 8 / 100, d = at - before;
            pieces++; last_at = at; last_n = n;
            if (d > tol) padded += d; else if (d < -tol) skipped += -d < n ? -d : n;
            if (now() > next) {
                next += 1;
                fprintf(stderr, "debug: frames %lld (%.2f s) samples %lld (%.2f s) pieces %lld last at %lld n %lld padded %lld skipped %lld ts %s\n",
                        (long long)rx.frames, (double)rx.frames * rx.pic.d / rx.pic.n, (long long)rx.samples, (double)rx.samples / rx.rate,
                        (long long)pieces, (long long)last_at, (long long)last_n, (long long)padded, (long long)skipped,
                        a.timestamp == NDIlib_recv_timestamp_undefined ? "timecode" : "timestamp");
            }
        }
        bool ok = true;
        // Timestamps say when the sender handed the sound over, so they
        // jitter: within 80 ms the piece simply comes next.
        int64_t tolerance = rx.rate * 8 / 100;
        if (at >= rx.samples - tolerance && at <= rx.samples + tolerance) at = rx.samples;
        if (at > rx.samples && at - rx.samples < 10 * (int64_t)rx.rate) ok = pad_sound(at);
        else if (at < rx.samples && rx.samples - at < 10 * (int64_t)rx.rate) skip = (int)(rx.samples - at < n ? rx.samples - at : n);
        if (ok && skip < n) {
            size_t need = (size_t)(n - skip) * ch;
            if (need > cap) { free(buf); cap = need; buf = malloc(cap * sizeof(float)); }
            if (!buf) ok = false;
            for (int i = skip; ok && i < n; i++)
                for (int c = 0; c < ch; c++) {
                    // Missing channels stay silent; extra ones are left out.
                    float s = c < a.no_channels ? *(float *)(a.p_data + (size_t)c * a.channel_stride_in_bytes + (size_t)i * sizeof(float)) : 0;
                    buf[(size_t)(i - skip) * ch + c] = s;
                }
            if (ok) ok = write_full(rx.afd, buf, need * sizeof(float));
            rx.samples += n - skip;
        }
        ndi.recv_free_audio_v3(rx.r, &a);
        if (!ok) break;
    }
    free(buf);
    stop_ffmpeg();
    close(rx.afd);
    return NULL;
}

static int run_receive(const char *name, bool audio, int argc, char **argv) {
    if (!load_ndi()) return 1;
    rx.r = open_source(name);
    if (!rx.r) return 1;
    rx.afd = -1;
    rx.rate = 48000;
    rx.channels = 2;
    double end;
    if (audio) {
        // The sound's format must be known before FFmpeg starts. It is read
        // before the first picture, which sets the time 0 of both; sound
        // older than that is dropped later.
        NDIlib_audio_frame_v3_t a;
        end = now() + 2;
        while (now() < end) {
            if (ndi.recv_capture_v3(rx.r, NULL, &a, NULL, 200) != NDIlib_frame_type_audio) continue;
            rx.rate = a.sample_rate;
            rx.channels = a.no_channels > 0 ? a.no_channels : 2;
            ndi.recv_free_audio_v3(rx.r, &a);
            break;
        }
        rx.zeros = calloc((size_t)rx.rate * rx.channels, sizeof(float));
        if (!rx.zeros) return 1;
    }
    NDIlib_video_frame_v2_t first;
    bool got = false;
    end = now() + 15;
    while (!got && now() < end) {
        if (ndi.recv_capture_v3(rx.r, &first, NULL, NULL, 500) != NDIlib_frame_type_video) continue;
        got = picture_of(&first, &rx.pic);
        if (!got) { ndi.recv_free_video_v2(rx.r, &first); return 1; }
    }
    if (!got) { fprintf(stderr, "no signal from the NDI source\n"); return 1; }
    rx.t0 = frame_time(first.timestamp, first.timecode);

    char size[32], rate[32], srate[16], chans[16];
    snprintf(size, sizeof size, "%dx%d", rx.pic.w, rx.pic.h);
    snprintf(rate, sizeof rate, "%d/%d", rx.pic.n, rx.pic.d);
    snprintf(srate, sizeof srate, "%d", rx.rate);
    snprintf(chans, sizeof chans, "%d", rx.channels);
    // The formats are known, so FFmpeg must not read ahead to study them: it
    // would read seconds of one pipe while the other one fills up.
    const char *in[] = {"-probesize", "32", "-analyzeduration", "0", "-f", "rawvideo", "-pix_fmt", rx.pic.alpha ? "bgra" : "uyvy422",
                        "-video_size", size, "-framerate", rate, "-thread_queue_size", "64", "-i", "pipe:5",
                        "-probesize", "32", "-analyzeduration", "0", "-f", "f32le", "-ar", srate, "-ac", chans,
                        "-thread_queue_size", "256", "-i", "pipe:6"};
    int nin = audio ? 30 : 16, found = 0;
    char **args = calloc((size_t)argc + nin + 1, sizeof *args);
    if (!args) return 1;
    int k = 0;
    for (int i = 0; i < argc; i++) {
        if (strcmp(argv[i], "@NDI_INPUT@") == 0) {
            for (int j = 0; j < nin; j++) args[k++] = (char *)in[j];
            found++;
        } else {
            args[k++] = argv[i];
        }
    }
    if (found != 1) { fprintf(stderr, "ndi-bridge: the FFmpeg arguments need @NDI_INPUT@ once\n"); return 2; }

    signal(SIGPIPE, SIG_IGN); // a write to a closed pipe then just fails
    int fds[2];
    if (!start_ffmpeg(args, true, fds)) return 1;
    rx.vfd = fds[0];
    if (audio) rx.afd = fds[1];
    else close(fds[1]);
    fprintf(stderr, "ndi-bridge: receiving \"%s\" (%dx%d at %d/%d%s%s) with NDI %s\n", name, rx.pic.w, rx.pic.h,
            rx.pic.n, rx.pic.d, rx.pic.interlaced ? ", interlaced" : "", audio ? ", with sound" : "", ndi.version());

    pthread_t vt, at;
    pthread_create(&vt, NULL, receive_video, &first);
    if (audio) pthread_create(&at, NULL, receive_audio, NULL);
    int code = wait_ffmpeg();
    pthread_join(vt, NULL); // both stop within half a second of FFmpeg's end
    if (audio) pthread_join(at, NULL);
    ndi.recv_destroy(rx.r);
    return code;
}

static int usage(void) {
    fprintf(stderr, "usage: ndi-bridge check | list [SECONDS] | probe SOURCE\n"
                    "       ndi-bridge send --name NAME [--groups G] [--on-demand] -- ffmpeg ARGS...\n"
                    "       ndi-bridge receive --source SOURCE [--audio] -- ffmpeg ARGS... (with @NDI_INPUT@)\n");
    return 2;
}

int main(int argc, char **argv) {
    if (argc < 2) return usage();
    const char *cmd = argv[1];
    if (strcmp(cmd, "check") == 0) {
        if (!load_ndi()) return 1;
        printf("%s\nndi-bridge %d\n", ndi.version(), BRIDGE_VERSION);
        return 0;
    }
    if (strcmp(cmd, "list") == 0) return run_list(argc > 2 ? atof(argv[2]) : 3);
    if (strcmp(cmd, "probe") == 0) return argc == 3 ? run_probe(argv[2]) : usage();
    const char *name = NULL, *groups = NULL;
    bool audio = false, on_demand = false;
    int i = 2;
    for (; i < argc; i++) {
        if (strcmp(argv[i], "--") == 0) { i++; break; }
        if ((strcmp(argv[i], "--name") == 0 || strcmp(argv[i], "--source") == 0) && i + 1 < argc) name = argv[++i];
        else if (strcmp(argv[i], "--groups") == 0 && i + 1 < argc) groups = argv[++i];
        else if (strcmp(argv[i], "--audio") == 0) audio = true;
        else if (strcmp(argv[i], "--on-demand") == 0) on_demand = true;
        else return usage();
    }
    if (!name || i >= argc) return usage();
    if (strcmp(cmd, "send") == 0) return run_send(name, groups, on_demand, argv + i);
    if (strcmp(cmd, "receive") == 0) return run_receive(name, audio, argc - i, argv + i);
    return usage();
}
