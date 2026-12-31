// FFmpeg as a child with two pipes, and the messages to the server.
#define _GNU_SOURCE
#include "bridge.h"
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static pid_t child;
static atomic_bool child_done;
atomic_bool stopping;

double now(void) { return (double)mono() / 1e9; }

static void line(FILE *to, const char *before, const char *format, va_list args) {
    char text[1024];
    vsnprintf(text, sizeof text, format, args);
    fprintf(to, "%s%s\n", before, text); // one call, so lines of two threads do not mix
    fflush(to);
}

void emit(const char *format, ...) {
    va_list args;
    va_start(args, format);
    line(stdout, "", format, args);
    va_end(args);
}

void complain(const char *format, ...) {
    va_list args;
    va_start(args, format);
    line(stderr, "tr10-bridge: ", format, args);
    va_end(args);
}

void stop_ffmpeg(void) {
    atomic_store(&stopping, true);
    if (child > 0 && !atomic_load(&child_done)) kill(child, SIGTERM);
}

bool read_full(int fd, void *buf, size_t n) {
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

bool write_full(int fd, const void *buf, size_t n) {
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

// A sender uses 3 and 4 of its FFmpeg (and BURST_FD, DATA_FD), a receiver 5 and 6. So
// a program that receives can stand between a sender and its FFmpeg, which
// then uses all of them.
// The pipes would get these numbers themselves, so they are moved above 10
// first (the same way as in ndi-bridge).
bool start_ffmpeg(char **argv, bool to_child, const int theirs[], int ours[], int count) {
    int p[4][2];
    for (int k = 0; k < count; k++) {
        int raw[2];
        if (pipe(raw)) { complain("no pipe"); return false; }
        for (int e = 0; e < 2; e++) {
            p[k][e] = fcntl(raw[e], F_DUPFD_CLOEXEC, 10);
            close(raw[e]);
            if (p[k][e] < 0) { complain("no pipe"); return false; }
        }
        fcntl(p[k][0], F_SETPIPE_SZ, 1 << 20);
    }
    int far = to_child ? 0 : 1, near = to_child ? 1 : 0;
    child = fork();
    if (child < 0) { complain("cannot start FFmpeg"); return false; }
    if (child == 0) {
        prctl(PR_SET_PDEATHSIG, SIGKILL); // FFmpeg ends with this program
        for (int k = 0; k < count; k++) dup2(p[k][far], theirs[k]);
        execvp(argv[0], argv);
        perror("tr10-bridge: cannot start FFmpeg");
        _exit(127);
    }
    for (int k = 0; k < count; k++) {
        close(p[k][far]);
        ours[k] = p[k][near];
    }
    return true;
}

pid_t start_coder(char **argv, int *in, int *out) {
    int a[2], b[2];
    if (pipe2(a, O_CLOEXEC) || pipe2(b, O_CLOEXEC)) { complain("no pipe"); return -1; }
    fcntl(a[0], F_SETPIPE_SZ, 1 << 20);
    fcntl(b[0], F_SETPIPE_SZ, 1 << 20);
    pid_t p = fork();
    if (p < 0) {
        complain("cannot start a second FFmpeg");
        for (int k = 0; k < 2; k++) close(a[k]), close(b[k]);
        return -1;
    }
    if (p == 0) {
        prctl(PR_SET_PDEATHSIG, SIGKILL);
        dup2(a[0], 0);
        dup2(b[1], 1);
        execvp(argv[0], argv);
        perror("tr10-bridge: cannot start a second FFmpeg");
        _exit(127);
    }
    close(a[0]);
    close(b[1]);
    *in = a[1];
    *out = b[0];
    return p;
}

int wait_ffmpeg(void (*tick)(void)) {
    int status = 0;
    double asked = 0;
    for (;;) {
        pid_t r = waitpid(child, &status, WNOHANG);
        if (r == child || (r < 0 && errno != EINTR)) break;
        usleep(200000);
        if (!atomic_load(&stopping)) tick();
        else if (!asked) asked = now();
        // An FFmpeg that hangs, or waits on a pipe nobody reads, ignores the polite way.
        if (asked && now() - asked > 2) kill(child, SIGKILL); // before the server does it to this program
    }
    atomic_store(&child_done, true);
    atomic_store(&stopping, true);
    return WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
}
