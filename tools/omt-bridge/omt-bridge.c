// omt-bridge: connects the stream server with Open Media Transport (OMT), in
// both directions. The protocol is described in libomtnet's PROTOCOL.md; the
// pictures are coded by libvmx, which is built into this program.
//
//   omt-bridge check                    prints the protocol and the helper's own version
//   omt-bridge probe HOST:PORT          prints the picture and sound of a source as JSON
//   omt-bridge send [--on-demand] -- ffmpeg ARGS...
//   omt-bridge receive --source HOST:PORT [--audio] -- ffmpeg ARGS...
//
// send: FFmpeg writes the picture as YUV4MPEG 4:2:0 or 4:2:2 to pipe:3 and, if
// the channel has sound, f32le 48 kHz stereo to pipe:4, both from time 0.
// "port N" says on which TCP port the source is offered; the server announces
// it. With --on-demand FFmpeg runs only while somebody receives, and up to 30
// seconds longer. "receivers N" is printed when N changes and at least every
// 5 seconds, so the server also notices when this program hangs.
//
// receive: the argument @OMT_INPUT@ in ARGS is replaced by FFmpeg inputs that
// read the picture (raw UYVY, or P216 when the source has 10 bit) from pipe:5
// and, with --audio, the sound (f32le) from pipe:6. Frames are placed by the
// source's timestamps: a missing picture repeats the previous one and missing
// sound becomes silence, so FFmpeg, which only counts frames and samples,
// keeps picture and sound in step. When the source changes its format or
// stops, omt-bridge ends and is started again by the server.
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <netdb.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <vmxcodec.h>

#define BRIDGE_VERSION 1

enum { METADATA = 1, VIDEO = 2, AUDIO = 4 };                           // kinds of frames
enum { INTERLACED = 1, PREVIEW = 8, HIGH_BIT_DEPTH = 16 };             // flags of a picture
enum { HEAD = 16, VIDEO_HEAD = 32, AUDIO_HEAD = 24 };                  // bytes
enum { VIDEO_MAX = 10485760, AUDIO_MAX = 1048576, TEXT_MAX = 65536 };  // bytes of one frame
#define VMX1 0x31584D56
#define FPA1 0x31415046
#define SECOND 10000000LL // of a timestamp

static pid_t child;
static atomic_bool child_done, stopping;

// ---- small things ----

static double now(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (double)t.tv_sec + (double)t.tv_nsec / 1e9;
}

static void complain(const char *format, ...) __attribute__((format(printf, 1, 2)));
static _Thread_local bool mute; // for a thread that tries again and again
static void complain(const char *format, ...) {
    if (mute) return;
    char text[512];
    va_list args;
    va_start(args, format);
    vsnprintf(text, sizeof text, format, args);
    va_end(args);
    fprintf(stderr, "omt-bridge: %s\n", text);
}

// A side that gives up stops FFmpeg, which would otherwise wait on its pipe.
static void stop_ffmpeg(void) {
    atomic_store(&stopping, true);
    if (child > 0 && !atomic_load(&child_done)) kill(child, SIGTERM);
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
    for (size_t n = 0; n + 1 < size; n++) {
        if (!read_full(fd, buf + n, 1)) return false;
        if (buf[n] == '\n') { buf[n] = 0; return true; }
    }
    return false;
}

// All numbers on the wire are little-endian.
static void put(uint8_t *p, uint64_t v, int bytes) { for (int i = 0; i < bytes; i++) p[i] = (uint8_t)(v >> 8 * i); }
static uint64_t get(const uint8_t *p, int bytes) {
    uint64_t v = 0;
    for (int i = 0; i < bytes; i++) v |= (uint64_t)p[i] << 8 * i;
    return v;
}
static int32_t get32(const uint8_t *p) { return (int32_t)get(p, 4); }

static void put_head(uint8_t *p, int type, int64_t timestamp, int metadata, size_t len) {
    p[0] = 1;
    p[1] = (uint8_t)type;
    put(p + 2, (uint64_t)timestamp, 8);
    put(p + 10, (uint64_t)metadata, 2);
    put(p + 12, len, 4);
}

// Starts FFmpeg with two pipes: on its descriptors 3 and 4 when it writes, on
// 5 and 6 when it reads (as ndi-bridge and tr10-bridge do). They are moved
// above 10 first, because they would get these numbers themselves.
static bool start_ffmpeg(char **argv, bool to_child, int ours[2]) {
    int p[2][2];
    for (int k = 0; k < 2; k++) {
        int raw[2];
        if (pipe(raw)) { complain("no pipe"); return false; }
        for (int e = 0; e < 2; e++) {
            p[k][e] = fcntl(raw[e], F_DUPFD_CLOEXEC, 10);
            close(raw[e]);
            if (p[k][e] < 0) { complain("no pipe"); return false; }
        }
        fcntl(p[k][0], F_SETPIPE_SZ, 1 << 20);
    }
    int theirs = to_child ? 0 : 1, mine = to_child ? 1 : 0;
    child = fork();
    if (child < 0) { complain("cannot start FFmpeg"); return false; }
    if (child == 0) {
        prctl(PR_SET_PDEATHSIG, SIGKILL); // FFmpeg ends with this program
        signal(SIGPIPE, SIG_DFL);
        dup2(p[0][theirs], to_child ? 5 : 3);
        dup2(p[1][theirs], to_child ? 6 : 4);
        execvp(argv[0], argv);
        perror("omt-bridge: cannot start FFmpeg");
        _exit(127);
    }
    for (int k = 0; k < 2; k++) {
        close(p[k][theirs]);
        ours[k] = p[k][mine];
    }
    return true;
}

static int exit_code(int status) { return WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status); }

static void tune(int fd) {
    int on = 1, idle = 5, limit = 10000;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &on, sizeof on);
    setsockopt(fd, SOL_SOCKET, SO_KEEPALIVE, &on, sizeof on);
    setsockopt(fd, IPPROTO_TCP, TCP_KEEPIDLE, &idle, sizeof idle);
    setsockopt(fd, IPPROTO_TCP, TCP_USER_TIMEOUT, &limit, sizeof limit); // milliseconds
}

// ---- send: connections ----

typedef struct {
    atomic_int users;
    int type;
    size_t len, preview; // bytes with the header; preview: when only a small picture is wanted
    uint8_t data[];
} message_t;

enum { QUEUE = 64, PICTURES = 3, CONNECTIONS = 64 };

typedef struct {
    bool used, closed;
    int fd;
    int wants;   // VIDEO, AUDIO
    bool preview;
    int quality; // 0 default, 1 low, 2 medium, 3 high
    int tally;   // 1 preview, 2 program
    pthread_cond_t wake;
    message_t *queue[QUEUE];
    int first, count, pictures; // pictures: how many of them wait
    double since;
} connection_t;

static struct {
    pthread_mutex_t m;
    connection_t c[CONNECTIONS];
    int tally;
    atomic_llong frames;    // pictures from FFmpeg
    atomic_llong start;     // timestamp of time 0 of the running FFmpeg, 0: not yet
} tx = {.m = PTHREAD_MUTEX_INITIALIZER};

static message_t *new_message(int type, size_t len) {
    message_t *m = malloc(sizeof *m + len);
    if (!m) return NULL;
    atomic_init(&m->users, 1);
    m->type = type;
    m->len = m->preview = len;
    return m;
}

static void release(message_t *m) {
    if (m && atomic_fetch_sub(&m->users, 1) == 1) free(m);
}

// Text goes out with its final NUL, as the protocol says; libomtnet leaves it out of commands.
static message_t *text_message(const char *text) {
    size_t n = strlen(text);
    message_t *m = new_message(METADATA, HEAD + n);
    if (!m) return NULL;
    put_head(m->data, METADATA, 0, 0, n);
    memcpy(m->data + HEAD, text, n);
    return m;
}

// Queues a frame; tx.m is held. A receiver that cannot follow misses pictures:
// each one is complete in itself.
static void queue(connection_t *c, message_t *m) {
    if (!m || c->closed || c->count == QUEUE || (m->type == VIDEO && c->pictures == PICTURES)) return;
    c->queue[(c->first + c->count++) % QUEUE] = m;
    c->pictures += m->type == VIDEO;
    atomic_fetch_add(&m->users, 1);
    pthread_cond_signal(&c->wake);
}

static void broadcast(message_t *m) {
    pthread_mutex_lock(&tx.m);
    for (int i = 0; i < CONNECTIONS; i++)
        if (tx.c[i].used && (m->type == METADATA || tx.c[i].wants & m->type)) queue(&tx.c[i], m);
    pthread_mutex_unlock(&tx.m);
}

static const char *tallies[] = { // the double = is part of the protocol
    "<OMTTally Preview=\"false\" Program==\"false\" />", "<OMTTally Preview=\"true\" Program==\"false\" />",
    "<OMTTally Preview=\"false\" Program==\"true\" />", "<OMTTally Preview=\"true\" Program==\"true\" />"};

// The lamps of all receivers together; tx.m is held.
static void update_tally(void) {
    int t = 0;
    for (int i = 0; i < CONNECTIONS; i++)
        if (tx.c[i].used) t |= tx.c[i].tally;
    if (t == tx.tally) return;
    tx.tally = t;
    message_t *m = text_message(tallies[t]);
    for (int i = 0; m && i < CONNECTIONS; i++)
        if (tx.c[i].used) queue(&tx.c[i], m);
    release(m);
}

static void *write_connection(void *arg) {
    connection_t *c = arg;
    pthread_mutex_lock(&tx.m);
    for (;;) {
        while (!c->count && !c->closed) pthread_cond_wait(&c->wake, &tx.m);
        if (c->closed) break;
        message_t *m = c->queue[c->first];
        c->first = (c->first + 1) % QUEUE;
        c->count--;
        bool small = m->type == VIDEO && c->preview;
        pthread_mutex_unlock(&tx.m);
        bool ok;
        if (small) {
            uint8_t head[HEAD + VIDEO_HEAD];
            memcpy(head, m->data, sizeof head);
            put(head + 12, m->preview - HEAD, 4);
            head[HEAD + 24] |= PREVIEW;
            ok = send(c->fd, head, sizeof head, MSG_MORE | MSG_NOSIGNAL) == sizeof head &&
                 write_full(c->fd, m->data + sizeof head, m->preview - sizeof head);
        } else ok = write_full(c->fd, m->data, m->len);
        bool video = m->type == VIDEO;
        release(m);
        pthread_mutex_lock(&tx.m);
        c->pictures -= video; // counts until it is out, so a slow line does not pile them up
        if (!ok) { c->closed = true; shutdown(c->fd, SHUT_RDWR); }
    }
    pthread_mutex_unlock(&tx.m);
    return NULL;
}

static void command(connection_t *c, const char *text) {
    static const char *qualities[] = {"Default", "Low", "Medium", "High"};
    pthread_mutex_lock(&tx.m);
    if (!strcmp(text, "<OMTSubscribe Video=\"true\" />")) c->wants |= VIDEO;
    else if (!strcmp(text, "<OMTSubscribe Audio=\"true\" />")) c->wants |= AUDIO;
    else if (!strcmp(text, "<OMTSettings Preview=\"true\" />")) c->preview = true;
    else if (!strcmp(text, "<OMTSettings Preview=\"false\" />")) c->preview = false;
    else if (!strncmp(text, "<OMTSettings Quality=\"", 22)) {
        for (int i = 0; i < 4; i++)
            if (!strncmp(text + 22, qualities[i], strlen(qualities[i]))) c->quality = i;
    } else
        for (int i = 0; i < 4; i++)
            if (!strcmp(text, tallies[i])) { c->tally = i; update_tally(); }
    pthread_mutex_unlock(&tx.m);
}

static void *serve(void *arg) {
    connection_t *c = arg;
    pthread_t writer;
    bool writing = !pthread_create(&writer, NULL, write_connection, c);
    char *text = malloc(TEXT_MAX + 1);
    uint8_t head[HEAD];
    while (writing && text && read_full(c->fd, head, HEAD)) {
        int32_t len = get32(head + 12);
        if (head[0] != 1 || head[1] != METADATA || len < 0 || len > TEXT_MAX || !read_full(c->fd, text, (size_t)len)) break;
        text[len] = 0;
        command(c, text);
    }
    free(text);
    pthread_mutex_lock(&tx.m);
    c->closed = true;
    shutdown(c->fd, SHUT_RDWR);
    pthread_cond_signal(&c->wake);
    pthread_mutex_unlock(&tx.m);
    if (writing) pthread_join(writer, NULL);
    pthread_mutex_lock(&tx.m);
    for (; c->count; c->count--, c->first = (c->first + 1) % QUEUE) release(c->queue[c->first]);
    close(c->fd);
    pthread_cond_destroy(&c->wake);
    c->used = false;
    update_tally();
    pthread_mutex_unlock(&tx.m);
    return NULL;
}

// All places are taken: the oldest connection that has not asked for anything
// has to go, so that silent ones cannot keep the receivers out. The next try
// of the new one finds its place. tx.m is held.
static void make_room(void) {
    connection_t *old = NULL;
    for (int i = 0; i < CONNECTIONS; i++) {
        connection_t *c = &tx.c[i];
        if (c->used && !c->closed && !(c->wants & (VIDEO | AUDIO)) && now() - c->since > 10 && (!old || c->since < old->since)) old = c;
    }
    if (old) {
        old->closed = true;
        shutdown(old->fd, SHUT_RDWR);
        pthread_cond_signal(&old->wake);
    }
}

static void *accept_all(void *arg) {
    int listener = *(int *)arg;
    message_t *hello = text_message("<OMTInfo ProductName=\"Polytron Webstreamer\" Manufacturer=\"Polytron Webstreamer\" Version=\"1\" />");
    for (;;) {
        int fd = accept4(listener, NULL, NULL, SOCK_CLOEXEC);
        if (fd < 0) { usleep(50000); continue; }
        tune(fd);
        pthread_mutex_lock(&tx.m);
        connection_t *c = NULL;
        for (int i = 0; i < CONNECTIONS && !c; i++)
            if (!tx.c[i].used) c = &tx.c[i];
        if (!c) make_room();
        else {
            *c = (connection_t){.used = true, .fd = fd, .since = now()};
            pthread_cond_init(&c->wake, NULL);
            queue(c, hello);
            message_t *m = text_message(tallies[tx.tally]);
            queue(c, m);
            release(m);
        }
        pthread_mutex_unlock(&tx.m);
        pthread_t t;
        if (!c) close(fd);
        else if (pthread_create(&t, NULL, serve, c)) {
            pthread_mutex_lock(&tx.m);
            for (; c->count; c->count--, c->first = (c->first + 1) % QUEUE) release(c->queue[c->first]);
            close(fd);
            c->used = false;
            pthread_mutex_unlock(&tx.m);
        } else pthread_detach(t);
    }
    return NULL;
}

// A receiver has two connections, one for the picture and one for the sound.
static int receivers(void) {
    static int last = -1;
    static double told;
    int video = 0, audio = 0;
    pthread_mutex_lock(&tx.m);
    for (int i = 0; i < CONNECTIONS; i++)
        if (tx.c[i].used && !tx.c[i].closed) {
            video += (tx.c[i].wants & VIDEO) != 0;
            audio += (tx.c[i].wants & AUDIO) != 0;
        }
    pthread_mutex_unlock(&tx.m);
    int n = video > audio ? video : audio;
    if (n != last || now() - told >= 5) {
        printf("receivers %d\n", n);
        fflush(stdout);
        last = n;
        told = now();
    }
    return n;
}

// The best quality somebody asks for; 0 when nobody wants pictures.
static int wanted_profile(void) {
    int quality = -1;
    pthread_mutex_lock(&tx.m);
    for (int i = 0; i < CONNECTIONS; i++)
        if (tx.c[i].used && tx.c[i].wants & VIDEO && tx.c[i].quality > quality) quality = tx.c[i].quality;
    pthread_mutex_unlock(&tx.m);
    return quality < 0 ? 0 : quality == 1 ? VMX_PROFILE_OMT_LQ : quality == 3 ? VMX_PROFILE_OMT_HQ : VMX_PROFILE_OMT_SQ;
}

// ---- send: picture and sound ----

// Picture k and sample j of FFmpeg both count from time 0, so their
// timestamps fit together exactly, however unevenly they arrive.
static int64_t stamp(int64_t media) {
    long long none = 0, t = (long long)(now() * SECOND);
    atomic_compare_exchange_strong(&tx.start, &none, t);
    return atomic_load(&tx.start) + media;
}

static void *send_video(void *arg) {
    int fd = *(int *)arg, w = 0, h = 0, fn = 25, fd_ = 1, an = 0, ad = 0;
    char head[512] = "", chroma[16] = "420jpeg", *rest = NULL;
    if (!read_line(fd, head, sizeof head) || strncmp(head, "YUV4MPEG2 ", 10)) {
        if (!atomic_load(&stopping) && head[0]) complain("the picture is not YUV4MPEG");
        stop_ffmpeg();
        return NULL;
    }
    for (char *t = strtok_r(head + 10, " ", &rest); t; t = strtok_r(NULL, " ", &rest)) {
        switch (t[0]) {
        case 'W': w = atoi(t + 1); break;
        case 'H': h = atoi(t + 1); break;
        case 'F': sscanf(t + 1, "%d:%d", &fn, &fd_); break;
        case 'A': sscanf(t + 1, "%d:%d", &an, &ad); break;
        case 'C': snprintf(chroma, sizeof chroma, "%s", t + 1); break;
        }
    }
    bool i420 = !strncmp(chroma, "420", 3);
    if (w < 16 || h < 16 || w > 7680 || h > 4320 || w % 2 || h % 2 || fn < 1 || fd_ < 1 || (!i420 && strncmp(chroma, "422", 3))) {
        complain("need 4:2:0 or 4:2:2 YUV4MPEG with an even size, got %dx%d C%s", w, h, chroma);
        stop_ffmpeg();
        return NULL;
    }
    size_t y = (size_t)w * h, c = i420 ? y / 4 : y / 2;
    uint8_t *planes = malloc(y + 2 * c + 64), *uyvy = i420 ? NULL : malloc(y * 2 + 64);
    float aspect = an > 0 && ad > 0 ? (float)w * (float)an / ((float)h * (float)ad) : (float)w / (float)h;
    VMX_INSTANCE *codec = NULL;
    int profile = 0;
    char frame[256];
    for (int64_t k = 0; planes && (i420 || uyvy) && read_line(fd, frame, sizeof frame) && !strncmp(frame, "FRAME", 5); k++) {
        if (!read_full(fd, planes, y + 2 * c)) break;
        atomic_fetch_add(&tx.frames, 1);
        int64_t time = stamp((int64_t)((__int128)k * SECOND * fd_ / fn));
        int want = wanted_profile();
        if (!want) continue; // nobody looks
        if (want != profile) {
            int quality = codec ? VMX_GetQuality(codec) : -1;
            if (codec) VMX_Destroy(codec);
            codec = VMX_Create((VMX_SIZE){w, h}, (VMX_PROFILE)want, VMX_COLORSPACE_UNDEFINED);
            if (!codec) { complain("the picture coder does not start"); break; }
            if (quality >= 0) VMX_SetQuality(codec, quality);
            profile = want;
        }
        VMX_ERR err;
        if (i420) err = VMX_EncodeYV12(codec, planes, w, planes + y, w / 2, planes + y + c, w / 2, 0);
        else {
            const uint8_t *u = planes + y, *v = u + c;
            for (size_t i = 0; i < y / 2; i++) {
                uyvy[4 * i] = u[i];
                uyvy[4 * i + 1] = planes[2 * i];
                uyvy[4 * i + 2] = v[i];
                uyvy[4 * i + 3] = planes[2 * i + 1];
            }
            err = VMX_EncodeUYVY(codec, uyvy, w * 2, 0);
        }
        size_t room = y * 2 + 65536 < VIDEO_MAX ? y * 2 + 65536 : VIDEO_MAX;
        message_t *m = err == VMX_ERR_OK ? new_message(VIDEO, HEAD + VIDEO_HEAD + room) : NULL;
        if (!m) continue;
        int len = VMX_SaveTo(codec, m->data + HEAD + VIDEO_HEAD, (int)room);
        if (len > 0) {
            m->len = HEAD + VIDEO_HEAD + (size_t)len;
            int small = VMX_GetEncodedPreviewLength(codec);
            m->preview = HEAD + VIDEO_HEAD + (size_t)(small > 0 && small < len ? small : len);
            put_head(m->data, VIDEO, time, 0, m->len - HEAD);
            uint8_t *e = m->data + HEAD;
            uint32_t a;
            memcpy(&a, &aspect, 4);
            put(e, VMX1, 4);
            put(e + 4, (uint64_t)w, 4);
            put(e + 8, (uint64_t)h, 4);
            put(e + 12, (uint64_t)fn, 4);
            put(e + 16, (uint64_t)fd_, 4);
            put(e + 20, a, 4);
            put(e + 24, 0, 4);
            put(e + 28, h >= 720 ? 709 : 601, 4);
            broadcast(m);
        } else VMX_SetQuality(codec, VMX_GetQuality(codec) - 10); // too big for a frame; it adjusts itself only after one that fits
        release(m);
    }
    if (codec) VMX_Destroy(codec);
    free(planes);
    free(uyvy);
    stop_ffmpeg();
    return NULL;
}

// Interleaved float stereo in 20 ms pieces goes out as planar float. A silent
// channel is left out. A channel without sound never writes here.
static void *send_audio(void *arg) {
    enum { SAMPLES = 960 };
    int fd = *(int *)arg;
    float in[SAMPLES * 2];
    for (int64_t j = 0; read_full(fd, in, sizeof in); j += SAMPLES) {
        int64_t time = stamp((int64_t)((__int128)j * SECOND / 48000));
        message_t *m = new_message(AUDIO, HEAD + AUDIO_HEAD + sizeof in);
        if (!m) break;
        float *out = (float *)(m->data + HEAD + AUDIO_HEAD);
        uint32_t active = 0;
        for (int c = 0; c < 2; c++) {
            bool sound = false;
            for (int i = 0; i < SAMPLES; i++) {
                float s = in[2 * i + c];
                memcpy(out + i, &s, sizeof s);
                sound |= s != 0;
            }
            if (sound) { active |= 1u << c; out += SAMPLES; }
        }
        m->len = (size_t)((uint8_t *)out - m->data);
        put_head(m->data, AUDIO, time, 0, m->len - HEAD);
        uint8_t *e = m->data + HEAD;
        put(e, FPA1, 4);
        put(e + 4, 48000, 4);
        put(e + 8, SAMPLES, 4);
        put(e + 12, 2, 4);
        put(e + 16, active, 4);
        put(e + 20, 0, 4);
        broadcast(m);
        release(m);
    }
    return NULL;
}

enum { LINGER = 30, STALL = 15 }; // seconds

// Waits for FFmpeg to end, and ends it when nobody receives any more (then
// *idle is set) or when it stops delivering pictures.
static int watch_ffmpeg(bool on_demand, bool *idle) {
    double alone = 0, fresh = now() + STALL, asked = 0; // starting takes longer
    int64_t seen = atomic_load(&tx.frames);
    bool stalled = false;
    int status = 0;
    for (;;) {
        pid_t r = waitpid(child, &status, WNOHANG);
        if (r == child || (r < 0 && errno != EINTR)) break;
        usleep(200000);
        double t = now();
        int64_t n = atomic_load(&tx.frames);
        if (n != seen) { seen = n; if (t > fresh) fresh = t; }
        if (receivers() > 0) alone = 0;
        else if (!alone) alone = t;
        if (!atomic_load(&stopping) && t - fresh > STALL) {
            complain("no new picture for %d seconds", STALL);
            stalled = true;
            stop_ffmpeg();
        }
        if (!atomic_load(&stopping) && on_demand && alone && t - alone > LINGER) {
            *idle = true;
            stop_ffmpeg();
        }
        // An FFmpeg that hangs, or waits on a pipe nobody reads, ignores the polite way.
        if (atomic_load(&stopping) && !asked) asked = t;
        if (asked && t - asked > 2) kill(child, SIGKILL); // before the server does it to this program
    }
    atomic_store(&child_done, true);
    atomic_store(&stopping, true);
    return stalled ? 1 : exit_code(status);
}

static int open_listener(void) {
    for (int port = 6400; port <= 6600; port++) { // the usual range
        int fd = socket(AF_INET6, SOCK_STREAM | SOCK_CLOEXEC, 0), off = 0;
        struct sockaddr_in6 a6 = {.sin6_family = AF_INET6, .sin6_port = htons((uint16_t)port)};
        struct sockaddr_in a4 = {.sin_family = AF_INET, .sin_port = htons((uint16_t)port)};
        bool ok;
        if (fd >= 0) {
            setsockopt(fd, IPPROTO_IPV6, IPV6_V6ONLY, &off, sizeof off);
            ok = !bind(fd, (struct sockaddr *)&a6, sizeof a6);
        } else { // a machine without IPv6
            fd = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
            ok = !bind(fd, (struct sockaddr *)&a4, sizeof a4);
        }
        if (ok && !listen(fd, 16)) {
            printf("port %d\n", port);
            fflush(stdout);
            return fd;
        }
        close(fd);
    }
    complain("no free TCP port between 6400 and 6600");
    return -1;
}

static int run_send(bool on_demand, char **ffmpeg) {
    static int listener;
    pthread_t t;
    if ((listener = open_listener()) < 0) return 1;
    if (pthread_create(&t, NULL, accept_all, &listener)) { complain("cannot start a thread"); return 1; }
    int code = 0;
    for (bool idle = true; idle;) {
        while (receivers() == 0 && on_demand) usleep(100000);
        idle = false;
        atomic_store(&child_done, false);
        atomic_store(&stopping, false);
        atomic_store(&tx.start, 0);
        int fds[2];
        if (!start_ffmpeg(ffmpeg, false, fds)) return 1;
        pthread_t vt, at;
        if (pthread_create(&vt, NULL, send_video, &fds[0]) || pthread_create(&at, NULL, send_audio, &fds[1])) {
            complain("cannot start a thread");
            return 1; // FFmpeg ends with this program
        }
        code = watch_ffmpeg(on_demand, &idle);
        pthread_join(vt, NULL); // both see the end of their pipe now
        pthread_join(at, NULL);
        close(fds[0]);
        close(fds[1]);
    }
    fflush(NULL);
    _exit(code); // the connections' threads use memory that ends with the program
}

// ---- receive ----

typedef struct {
    int w, h, n, d;
    bool interlaced, deep;
    int colour;
} picture_t;

typedef struct {
    uint8_t *data;
    size_t cap;
    int len, meta; // of the frame without its first header; of the text at its end
    int64_t time;
} frame_t;

enum { WAITING = 32 };

typedef struct {
    const char *source;
    int fd, type, room; // how many frames may wait: few pictures, more sound
    pthread_mutex_t m;
    pthread_cond_t wake;
    frame_t q[WAITING];
    int first, count;
    bool ended;
} line_t;

static struct {
    line_t video, audio;
    picture_t pic;
    int vfd, afd;       // pipes to FFmpeg
    int rate, channels; // of the sound pipe
    atomic_llong t0;    // the source's time of picture 0
    atomic_llong frames;
    atomic_llong latest; // the source's time of the newest picture that arrived
} rx;

static bool send_text(int fd, const char *text) {
    message_t *m = text_message(text);
    bool ok = m && write_full(fd, m->data, m->len);
    release(m);
    return ok;
}

static int connect_to(const char *source) {
    char host[256];
    const char *colon = strrchr(source, ':');
    if (!colon || (size_t)(colon - source) >= sizeof host) { complain("the address needs a port"); return -1; }
    memcpy(host, source, (size_t)(colon - source));
    host[colon - source] = 0;
    char *h = host;
    if (*h == '[' && h[strlen(h) - 1] == ']') { h[strlen(h) - 1] = 0; h++; }
    struct addrinfo hints = {.ai_socktype = SOCK_STREAM}, *list = NULL;
    if (getaddrinfo(h, colon + 1, &hints, &list)) { complain("%s is not known on the network", h); return -1; }
    int fd = -1;
    for (struct addrinfo *a = list; a && fd < 0; a = a->ai_next) {
        fd = socket(a->ai_family, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
        if (fd < 0) continue;
        int size = 8 << 20, err = 0;
        socklen_t n = sizeof err;
        setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &size, sizeof size);
        struct pollfd p = {.fd = fd, .events = POLLOUT};
        if ((connect(fd, a->ai_addr, a->ai_addrlen) && errno != EINPROGRESS) || poll(&p, 1, 2000) != 1 ||
            getsockopt(fd, SOL_SOCKET, SO_ERROR, &err, &n) || err) {
            close(fd);
            fd = -1;
        }
    }
    freeaddrinfo(list);
    if (fd < 0) { complain("no signal"); return -1; }
    fcntl(fd, F_SETFL, 0);
    struct timeval quiet = {.tv_sec = 5};
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &quiet, sizeof quiet);
    tune(fd);
    return fd;
}

// The sound may pause, and its connection may break without the one of the
// picture: it is opened again, and silence fills the gap.
static bool wait_for_sound(line_t *l) {
    struct pollfd p = {.fd = l->fd, .events = POLLIN};
    while (!atomic_load(&stopping))
        if (poll(&p, 1, 500) > 0) return true;
    return false;
}

static bool open_sound_again(line_t *l) {
    mute = true;
    close(l->fd);
    l->fd = -1;
    while (!atomic_load(&stopping)) {
        sleep(2);
        if ((l->fd = connect_to(l->source)) < 0) continue;
        if (send_text(l->fd, "<OMTSubscribe Audio=\"true\" />")) return true;
        close(l->fd);
        l->fd = -1;
    }
    return false;
}

// Reads frames as fast as they come. When FFmpeg cannot follow, the oldest
// one waiting is given up; the source is never held up.
static void *read_line_frames(void *arg) {
    line_t *l = arg;
    frame_t f = {0};
    uint8_t head[HEAD];
    double began = now();
    for (;;) {
        if (l->type == AUDIO && !wait_for_sound(l)) break;
        if (!read_full(l->fd, head, HEAD)) {
            if (l->type == AUDIO && open_sound_again(l)) continue;
            break;
        }
        int type = head[1];
        int64_t len = get32(head + 12);
        f.meta = (int)get(head + 10, 2);
        f.time = (int64_t)get(head + 2, 8);
        if (f.time > 1LL << 60 || f.time < -(1LL << 60)) f.time = 0; // nonsense, and the differences must fit
        int64_t limit = type == VIDEO ? VIDEO_MAX + VIDEO_HEAD : type == AUDIO ? AUDIO_MAX + AUDIO_HEAD : TEXT_MAX;
        int extra = type == VIDEO ? VIDEO_HEAD : type == AUDIO ? AUDIO_HEAD : 0;
        if (head[0] != 1 || (type != VIDEO && type != AUDIO && type != METADATA) || len > limit || len < (int64_t)extra + (extra ? f.meta : 0)) {
            complain("this is not an OMT source");
            break;
        }
        if (f.cap < (size_t)len + 64) {
            free(f.data);
            f.cap = (size_t)len * 5 / 4 + 4096;
            if (!(f.data = malloc(f.cap))) break;
        }
        if (!read_full(l->fd, f.data, (size_t)len)) {
            if (l->type == AUDIO && open_sound_again(l)) continue;
            break;
        }
        f.len = (int)len;
        if (type == METADATA) {
            f.data[len] = 0;
            if (!strncmp((char *)f.data, "<OMTRedirect", 12) && !strstr((char *)f.data, "NewAddress=\"\""))
                complain("the source points to another one: %.200s", (char *)f.data);
        }
        if (type != l->type) continue;
        if (type == VIDEO) atomic_store(&rx.latest, f.time);
        pthread_mutex_lock(&l->m);
        if (l->count == l->room) { l->first = (l->first + 1) % l->room; l->count--; }
        frame_t *slot = &l->q[(l->first + l->count++) % l->room], old = *slot; // the buffers change places
        *slot = f;
        f = old;
        pthread_cond_signal(&l->wake);
        pthread_mutex_unlock(&l->m);
    }
    free(f.data);
    if (l->type == VIDEO && !atomic_load(&stopping) && now() - began > 5.5) complain("the source stopped sending");
    pthread_mutex_lock(&l->m);
    l->ended = true;
    pthread_cond_signal(&l->wake);
    pthread_mutex_unlock(&l->m);
    return NULL;
}

// Takes the next frame and gives the buffer of the one before back.
static bool next_frame(line_t *l, frame_t *f, double seconds) {
    struct timespec until;
    clock_gettime(CLOCK_MONOTONIC, &until);
    int64_t t = until.tv_nsec + (int64_t)(seconds * 1e9);
    until.tv_sec += t / 1000000000;
    until.tv_nsec = t % 1000000000;
    pthread_mutex_lock(&l->m);
    while (!l->count && !l->ended && !pthread_cond_timedwait(&l->wake, &l->m, &until)) {}
    bool got = l->count > 0;
    if (got) {
        frame_t old = *f;
        *f = l->q[l->first];
        l->q[l->first] = old;
        l->first = (l->first + 1) % l->room;
        l->count--;
    }
    pthread_mutex_unlock(&l->m);
    return got;
}

static bool open_line(line_t *l, const char *source, int type) {
    pthread_t t;
    l->type = type;
    l->room = type == VIDEO ? 4 : WAITING;
    pthread_mutex_init(&l->m, NULL);
    pthread_condattr_t steady; // nobody can set this clock
    pthread_condattr_init(&steady);
    pthread_condattr_setclock(&steady, CLOCK_MONOTONIC);
    pthread_cond_init(&l->wake, &steady);
    l->source = source;
    if ((l->fd = connect_to(source)) < 0) return false;
    bool ok = type == VIDEO ? send_text(l->fd, "<OMTSubscribe Metadata=\"true\" />") && send_text(l->fd, "<OMTSubscribe Video=\"true\" />") &&
                                  send_text(l->fd, "<OMTSettings Quality=\"High\" />")
                            : send_text(l->fd, "<OMTSubscribe Audio=\"true\" />");
    return ok && !pthread_create(&t, NULL, read_line_frames, l) && !pthread_detach(t);
}

static bool picture_of(const frame_t *f, picture_t *p) {
    const uint8_t *e = f->data;
    int flags = get32(e + 24);
    *p = (picture_t){.w = get32(e + 4), .h = get32(e + 8), .n = get32(e + 12), .d = get32(e + 16),
                     .interlaced = flags & INTERLACED, .deep = flags & HIGH_BIT_DEPTH, .colour = get32(e + 28)};
    if (get32(e) != VMX1 || flags & PREVIEW || p->w < 16 || p->h < 16 || p->w > 7680 || p->h > 4320 || p->w % 2 || p->h % 2 ||
        p->n < 1 || p->d < 1 || (double)p->n / p->d > 240 || (double)p->n / p->d < 1) {
        complain("the picture has an unknown format");
        return false;
    }
    return true;
}

static bool sound_of(const frame_t *f, int *rate, int *channels, int *samples) {
    const uint8_t *e = f->data;
    *rate = get32(e + 4);
    *samples = get32(e + 8);
    *channels = get32(e + 12);
    if (get32(e) != FPA1 || *rate < 8000 || *rate > 192000 || *channels < 1 || *channels > 32 || *samples < 1 || *samples > AUDIO_MAX / 4) return false;
    int64_t active = __builtin_popcount((uint32_t)get(e + 16, 4) & (uint32_t)((1ull << *channels) - 1));
    return active * *samples * 4 <= f->len - AUDIO_HEAD - f->meta;
}

static size_t picture_size(const picture_t *p) { return (size_t)p->w * p->h * (p->deep ? 4 : 2); }

static bool decode(VMX_INSTANCE *codec, const frame_t *f, const picture_t *p, uint8_t *out) {
    if (VMX_LoadFrom(codec, f->data + VIDEO_HEAD, f->len - VIDEO_HEAD - f->meta) != VMX_ERR_OK) return false;
    return (p->deep ? VMX_DecodeP216(codec, out, p->w * 2) : VMX_DecodeUYVY(codec, out, p->w * 2)) == VMX_ERR_OK;
}

// Gaps up to 10 seconds are filled in; a bigger jump of the source's clock moves time 0.
static void *write_video(void *arg) {
    frame_t f = *(frame_t *)arg;
    size_t size = picture_size(&rx.pic), room = size + (size_t)rx.pic.w * 4 * 32 + 64;
    uint8_t *pic = NULL, *last = NULL;
    VMX_INSTANCE *codec = VMX_Create((VMX_SIZE){rx.pic.w, rx.pic.h}, VMX_PROFILE_OMT_HQ, VMX_COLORSPACE_UNDEFINED);
    bool ok = codec && !posix_memalign((void **)&pic, 64, room) && !posix_memalign((void **)&last, 64, room), have = false;
    double limit = 10.0 * rx.pic.n / rx.pic.d, drift = 0;
    int64_t broken = 0;
    while (ok && !atomic_load(&stopping)) {
        picture_t p;
        if (!picture_of(&f, &p) || p.w != rx.pic.w || p.h != rx.pic.h || p.deep != rx.pic.deep || (int64_t)p.n * rx.pic.d != (int64_t)rx.pic.n * p.d) {
            complain("the picture changed, starting again");
            break;
        }
        if (decode(codec, &f, &p, pic)) {
            // Where this picture belongs, counted from the first one.
            int64_t frames = atomic_load(&rx.frames), t0 = atomic_load(&rx.t0);
            double at = (double)(f.time - t0) * rx.pic.n / ((double)rx.pic.d * SECOND), off = at - (double)frames;
            int64_t repeat = 0;
            bool skip = false;
            if (fabs(off) > limit) { // the sound follows
                atomic_store(&rx.t0, f.time - (int64_t)((double)frames * SECOND * rx.pic.d / rx.pic.n));
                drift = 0;
            } else if (off > 2.5) {
                repeat = llround(off);
                drift = 0;
            } else if (off < -2.5) skip = true;
            else { // timestamps can jitter: only a lasting difference counts
                drift += (off - drift) / 16;
                if (drift > 0.75) { repeat = 1; drift -= 1; }
                else if (drift < -0.75) { skip = true; drift += 1; }
            }
            for (; ok && have && repeat > 0; repeat--) {
                ok = write_full(rx.vfd, last, size);
                atomic_fetch_add(&rx.frames, 1);
            }
            if (ok && !skip) {
                ok = write_full(rx.vfd, pic, size);
                atomic_fetch_add(&rx.frames, 1);
            }
            uint8_t *x = last;
            last = pic;
            pic = x;
            have = true;
        } else if (broken++ % 1000 == 0) complain("a picture could not be decoded");
        double quiet = now();
        while (ok && !next_frame(&rx.video, &f, 0.5) && !atomic_load(&stopping))
            if (rx.video.ended || now() - quiet > 5) ok = false;
    }
    stop_ffmpeg();
    close(rx.vfd); // FFmpeg may be waiting to read from it
    return NULL;
}

static bool pad_sound(int64_t *samples, int64_t to) {
    static const float zeros[4800 * 32];
    while (*samples < to) {
        int64_t n = to - *samples < 4800 ? to - *samples : 4800;
        if (!write_full(rx.afd, zeros, (size_t)n * (size_t)rx.channels * sizeof(float))) return false;
        *samples += n;
    }
    return true;
}

static void *write_audio(void *arg) {
    (void)arg;
    frame_t f = {0};
    float *buf = NULL;
    size_t cap = 0;
    int64_t have = 0; // sample frames written
    double drift = 0, apart = 0;
    bool ok = true;
    while (ok && !atomic_load(&stopping)) {
        // Where the picture is. While FFmpeg waits for the first sound it reads
        // no pictures, so those that arrived count, not only those written.
        int64_t picture = (int64_t)((double)atomic_load(&rx.frames) * rx.rate * rx.pic.d / rx.pic.n);
        int64_t arrived = (int64_t)((double)(atomic_load(&rx.latest) - atomic_load(&rx.t0)) * rx.rate / SECOND);
        if (arrived > picture && arrived - picture < 10 * (int64_t)rx.rate) picture = arrived;
        if (!next_frame(&rx.audio, &f, 0.1)) {
            // No sound: once it is 200 ms behind the picture, fill in silence.
            if (have < picture - rx.rate / 5) ok = pad_sound(&have, picture - rx.rate / 10);
            if (rx.audio.ended) usleep(50000);
            continue;
        }
        int rate, channels, n;
        if (!sound_of(&f, &rate, &channels, &n) || rate != rx.rate) {
            complain("the sound changed, starting again");
            break;
        }
        // Where this piece belongs, counted in sample frames from picture 0.
        int64_t at = llround((double)(f.time - atomic_load(&rx.t0)) * rate / SECOND), off = at - have, ten = 10 * (int64_t)rate;
        int skip = 0;
        if (off > ten || off < -ten) {
            // Much older than the picture, or its thread will see the jump and
            // move time 0. When that does not happen, the source has two clocks:
            // then the sound simply goes on.
            if (!apart) apart = now();
            if (now() - apart < 2) continue;
            off = 0;
        } else apart = 0;
        if (off > rate / 20) { ok = pad_sound(&have, at); drift = 0; }
        else if (off < -rate / 20) { skip = -off < n ? (int)-off : n; drift = 0; }
        else { // timestamps can jitter: only a lasting difference counts
            drift += ((double)off - drift) / 32;
            if (drift > rate / 100.0) { ok = pad_sound(&have, have + (int64_t)drift); drift = 0; }
            else if (drift < -rate / 100.0) { skip = (int)-drift < n ? (int)-drift : n; drift = 0; }
        }
        if (!ok || skip == n) continue;
        size_t need = (size_t)(n - skip) * (size_t)rx.channels;
        if (need > cap) { free(buf); cap = need; if (!(buf = malloc(cap * sizeof *buf))) break; }
        memset(buf, 0, need * sizeof *buf);
        uint32_t active = (uint32_t)get(f.data + 16, 4);
        const uint8_t *plane = f.data + AUDIO_HEAD;
        for (int c = 0; c < channels; c++) { // silent channels are not in the frame
            if (!(active >> c & 1)) continue;
            if (c < rx.channels)
                for (int i = skip; i < n; i++) memcpy(&buf[(size_t)(i - skip) * (size_t)rx.channels + (size_t)c], plane + (size_t)i * 4, 4);
            plane += (size_t)n * 4;
        }
        ok = write_full(rx.afd, buf, need * sizeof *buf);
        have += n - skip;
    }
    stop_ffmpeg();
    close(rx.afd);
    return NULL;
}

static int run_probe(const char *source) {
    static line_t v, a;
    frame_t f = {0}, s = {0};
    picture_t p;
    int rate = 0, channels = 0, samples;
    if (!open_line(&v, source, VIDEO)) return 1;
    if (!next_frame(&v, &f, 8)) { complain("no signal"); return 1; }
    if (!picture_of(&f, &p)) return 1;
    bool sound = open_line(&a, source, AUDIO) && next_frame(&a, &s, 1.5) && sound_of(&s, &rate, &channels, &samples);
    printf("{\"width\":%d,\"height\":%d,\"rateN\":%d,\"rateD\":%d,\"interlaced\":%s,\"deep\":%s,\"colour\":%d,\"audio\":%s,\"sampleRate\":%d,\"channels\":%d}\n",
           p.w, p.h, p.n, p.d, p.interlaced ? "true" : "false", p.deep ? "true" : "false", p.colour, sound ? "true" : "false", rate, channels);
    fflush(NULL);
    _exit(0);
}

static int run_receive(const char *source, bool audio, int argc, char **argv) {
    static frame_t first;
    frame_t s = {0};
    int samples;
    rx.rate = 48000;
    rx.channels = 2;
    // The sound's format must be known before FFmpeg starts. It is read before
    // the first picture, which sets the time 0 of both.
    if (audio && !open_line(&rx.audio, source, AUDIO)) return 1;
    if (!open_line(&rx.video, source, VIDEO)) return 1;
    if (audio && next_frame(&rx.audio, &s, 2) && !sound_of(&s, &rx.rate, &rx.channels, &samples)) { complain("the sound has an unknown format"); return 1; }
    if (!next_frame(&rx.video, &first, 15)) { complain("no signal"); return 1; }
    if (!picture_of(&first, &rx.pic)) return 1;
    atomic_store(&rx.t0, first.time);

    char size[32], rate[32], srate[16], chans[16];
    snprintf(size, sizeof size, "%dx%d", rx.pic.w, rx.pic.h);
    snprintf(rate, sizeof rate, "%d/%d", rx.pic.n, rx.pic.d);
    snprintf(srate, sizeof srate, "%d", rx.rate);
    snprintf(chans, sizeof chans, "%d", rx.channels);
    // The formats are known, so FFmpeg must not read ahead to study them.
    const char *in[] = {"-probesize", "32", "-analyzeduration", "0", "-f", "rawvideo", "-pix_fmt", rx.pic.deep ? "p216le" : "uyvy422",
                        "-video_size", size, "-framerate", rate, "-thread_queue_size", "64", "-i", "pipe:5",
                        "-probesize", "32", "-analyzeduration", "0", "-f", "f32le", "-ar", srate, "-ac", chans,
                        "-thread_queue_size", "256", "-i", "pipe:6"};
    int nin = audio ? 30 : 16, found = 0, k = 0;
    char **args = calloc((size_t)(argc + nin + 1), sizeof *args);
    if (!args) return 1;
    for (int i = 0; i < argc; i++) {
        if (strcmp(argv[i], "@OMT_INPUT@")) { args[k++] = argv[i]; continue; }
        if (found++) continue;
        for (int j = 0; j < nin; j++) args[k++] = (char *)in[j];
    }
    if (found != 1) { complain("the FFmpeg arguments need @OMT_INPUT@ once"); return 2; }
    int fds[2];
    if (!start_ffmpeg(args, true, fds)) return 1;
    rx.vfd = fds[0];
    rx.afd = fds[1];
    if (!audio) close(rx.afd);
    pthread_t t;
    if (pthread_create(&t, NULL, write_video, &first) || (audio && pthread_create(&t, NULL, write_audio, NULL))) return 1;
    int status = 0;
    int64_t seen = 0;
    double fresh = now();
    for (double asked = 0;;) {
        pid_t r = waitpid(child, &status, WNOHANG);
        if (r == child || (r < 0 && errno != EINTR)) break;
        usleep(100000);
        if (atomic_load(&rx.frames) != seen) { seen = atomic_load(&rx.frames); fresh = now(); }
        else if (!atomic_load(&stopping) && now() - fresh > 6) {
            complain("the picture stands still, starting again");
            stop_ffmpeg();
        }
        if (atomic_load(&stopping) && !asked) asked = now();
        if (asked && now() - asked > 2) kill(child, SIGKILL);
    }
    fflush(NULL);
    _exit(exit_code(status)); // the threads use memory that ends with the program
}

static int usage(void) {
    fprintf(stderr, "usage: omt-bridge check | probe HOST:PORT\n"
                    "       omt-bridge send [--on-demand] -- ffmpeg ARGS...\n"
                    "       omt-bridge receive --source HOST:PORT [--audio] -- ffmpeg ARGS... (with @OMT_INPUT@)\n");
    return 2;
}

int main(int argc, char **argv) {
    if (argc < 2) return usage();
    const char *cmd = argv[1], *source = NULL;
    signal(SIGPIPE, SIG_IGN); // a write to a closed connection then just fails
#ifdef __x86_64__
    // Without these the picture coder would not stop, but calculate wrongly.
    if (!__builtin_cpu_supports("sse4.2") || !__builtin_cpu_supports("lzcnt") || !__builtin_cpu_supports("bmi")) {
        fprintf(stderr, "OMT cannot run on this processor\n");
        return 1;
    }
#endif
    if (!strcmp(cmd, "check")) {
        printf("1.0\nomt-bridge %d\n", BRIDGE_VERSION);
        return 0;
    }
    if (!strcmp(cmd, "probe")) return argc == 3 ? run_probe(argv[2]) : usage();
    bool audio = false, on_demand = false;
    int i = 2;
    for (; i < argc; i++) {
        if (!strcmp(argv[i], "--")) { i++; break; }
        if (!strcmp(argv[i], "--source") && i + 1 < argc) source = argv[++i];
        else if (!strcmp(argv[i], "--audio")) audio = true;
        else if (!strcmp(argv[i], "--on-demand")) on_demand = true;
        else return usage();
    }
    if (i >= argc) return usage();
    if (!strcmp(cmd, "send")) return run_send(on_demand, argv + i);
    if (!strcmp(cmd, "receive") && source) return run_receive(source, audio, argc - i, argv + i);
    return usage();
}
