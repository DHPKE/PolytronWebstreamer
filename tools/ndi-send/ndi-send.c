// ndi-send: sends one channel as an NDI source.
//
//   ndi-send --check                       prints the NDI version, or why NDI cannot be used
//   ndi-send --name NAME [--groups G] -- ffmpeg ARGS...
//
// It starts FFmpeg with ARGS. FFmpeg must write the picture as YUV4MPEG
// (yuv422p) to pipe:3 and the sound as f32le, 48 kHz, stereo, to pipe:4.
// The picture is repacked to UYVY, the sound to planar float, and both are
// sent with the NDI library, which is loaded when the program starts
// (libndi.so.6, or the folder in NDI_RUNTIME_DIR_V6). Build it with the NDI
// SDK's include folder; it does not link against NDI, so it also runs, and
// says so, where NDI is not installed.
//
// When FFmpeg ends, ndi-send ends with its exit code; when ndi-send is
// killed, FFmpeg is killed too.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <unistd.h>

#include <Processing.NDI.Lib.h>

static struct {
    bool (*initialize)(void);
    const char *(*version)(void);
    NDIlib_send_instance_t (*send_create)(const NDIlib_send_create_t *);
    void (*send_destroy)(NDIlib_send_instance_t);
    void (*send_send_video_v2)(NDIlib_send_instance_t, const NDIlib_video_frame_v2_t *);
    void (*send_send_audio_v3)(NDIlib_send_instance_t, const NDIlib_audio_frame_v3_t *);
} ndi;

static NDIlib_send_instance_t sender;
static pid_t child;
static volatile sig_atomic_t child_done;

// A reader that gives up stops FFmpeg, which would otherwise wait on a full pipe.
static void stop_ffmpeg(void) {
    if (!child_done) kill(child, SIGTERM);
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
#undef SYM
    if (!ndi.initialize()) {
        fprintf(stderr, "NDI cannot run on this processor\n");
        return false;
    }
    return true;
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

static bool read_line(int fd, char *buf, size_t size) {
    size_t n = 0;
    while (n + 1 < size) {
        if (!read_full(fd, buf + n, 1)) return false;
        if (buf[n] == '\n') { buf[n] = 0; return true; }
        n++;
    }
    return false;
}

// Picture: YUV4MPEG with 4:2:2 planes, repacked to UYVY as NDI expects.
static void *video_loop(void *arg) {
    int fd = *(int *)arg;
    char head[512];
    if (!read_line(fd, head, sizeof head) || strncmp(head, "YUV4MPEG2 ", 10) != 0) {
        fprintf(stderr, "ndi-send: the picture is not YUV4MPEG\n");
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
    if (w <= 0 || h <= 0 || w % 2 || strncmp(chroma, "422", 3) != 0) {
        fprintf(stderr, "ndi-send: need 4:2:2 YUV4MPEG with an even width, got %dx%d C%s\n", w, h, chroma);
        stop_ffmpeg();
        return NULL;
    }
    size_t ysize = (size_t)w * h, csize = (size_t)(w / 2) * h;
    uint8_t *planes = malloc(ysize + 2 * csize), *uyvy = malloc(ysize * 2);
    if (!planes || !uyvy) return NULL;
    float aspect = (an > 0 && ad > 0) ? (float)w * an / ((float)h * ad) : (float)w / h;
    char frame[256];
    while (read_line(fd, frame, sizeof frame) && strncmp(frame, "FRAME", 5) == 0) {
        if (!read_full(fd, planes, ysize + 2 * csize)) break;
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
static void *audio_loop(void *arg) {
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
    stop_ffmpeg();
    return NULL;
}

int main(int argc, char **argv) {
    const char *name = NULL, *groups = NULL;
    int i = 1;
    if (argc == 2 && strcmp(argv[1], "--check") == 0) {
        if (!load_ndi()) return 1;
        printf("%s\n", ndi.version());
        return 0;
    }
    for (; i < argc; i++) {
        if (strcmp(argv[i], "--") == 0) { i++; break; }
        if (strcmp(argv[i], "--name") == 0 && i + 1 < argc) name = argv[++i];
        else if (strcmp(argv[i], "--groups") == 0 && i + 1 < argc) groups = argv[++i];
        else { fprintf(stderr, "usage: ndi-send --check | --name NAME [--groups G] -- ffmpeg ARGS...\n"); return 2; }
    }
    if (!name || i >= argc) { fprintf(stderr, "usage: ndi-send --check | --name NAME [--groups G] -- ffmpeg ARGS...\n"); return 2; }
    if (!load_ndi()) return 1;

    // The pipes would get descriptors 3 to 6 themselves, so move them above
    // 10 first; dup2 onto 3 and 4 would otherwise overwrite one of them.
    int vp[2], ap[2];
    if (pipe(vp) || pipe(ap)) { perror("ndi-send: pipe"); return 1; }
    for (int k = 0; k < 2; k++) {
        int a = fcntl(vp[k], F_DUPFD_CLOEXEC, 10), b = fcntl(ap[k], F_DUPFD_CLOEXEC, 10);
        if (a < 0 || b < 0) { perror("ndi-send: fcntl"); return 1; }
        close(vp[k]); close(ap[k]);
        vp[k] = a; ap[k] = b;
    }
    child = fork();
    if (child < 0) { perror("ndi-send: fork"); return 1; }
    if (child == 0) {
        prctl(PR_SET_PDEATHSIG, SIGKILL); // FFmpeg ends with ndi-send
        // dup2 clears close-on-exec on 3 and 4; the moved ends close on exec.
        dup2(vp[1], 3);
        dup2(ap[1], 4);
        execvp(argv[i], argv + i);
        perror("ndi-send: cannot start FFmpeg");
        _exit(127);
    }
    // The readers keep the moved descriptors: the NDI library may own 3 or 4 here.
    close(vp[1]); close(ap[1]);

    NDIlib_send_create_t opts = {.p_ndi_name = name, .p_groups = groups, .clock_video = false, .clock_audio = false};
    sender = ndi.send_create(&opts);
    if (!sender) { fprintf(stderr, "ndi-send: NDI could not create the source %s\n", name); kill(child, SIGKILL); return 1; }
    fprintf(stderr, "ndi-send: sending \"%s\" with NDI %s\n", name, ndi.version());

    pthread_t vt, at;
    pthread_create(&vt, NULL, video_loop, &vp[0]);
    pthread_create(&at, NULL, audio_loop, &ap[0]);
    int status = 0;
    while (waitpid(child, &status, 0) < 0 && errno == EINTR) {}
    child_done = 1;
    pthread_join(vt, NULL); // both see the end of their pipe now
    pthread_join(at, NULL);
    ndi.send_destroy(sender);
    return WIFEXITED(status) ? WEXITSTATUS(status) : 1;
}
