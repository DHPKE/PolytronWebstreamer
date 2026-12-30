// Where the streams of a sender go. The server writes a small file with a line
// for each stream, and replaces it when somebody switches or moves one:
//
//   video 3 on 239.255.40.1:5004 - /run/polytron-webstreamer/keys/out-1a2b
//
// That is the stream, a number that also changes when it is only to be applied
// again, on or off, the addresses on the two networks and the file with the
// key; "-" stands for none. So one stream changes and the others go on.
#include "bridge.h"
#include <arpa/inet.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>

const char *const kinds[KINDS] = {"video", "audio", "data"};

bool read_group(const char *s, struct sockaddr_in *to) {
    char host[64];
    int port;
    if (sscanf(s, "%63[0-9.]:%d", host, &port) != 2 || port < 1024 || port > 65534) return false;
    *to = (struct sockaddr_in){.sin_family = AF_INET, .sin_port = htons((uint16_t)port)};
    return inet_pton(AF_INET, host, &to->sin_addr) == 1;
}

bool file_changed(const char *file, struct stat *known) {
    struct stat st;
    if (stat(file, &st)) return false;
    bool same = st.st_ino == known->st_ino && st.st_mtim.tv_sec == known->st_mtim.tv_sec && st.st_mtim.tv_nsec == known->st_mtim.tv_nsec;
    *known = st;
    return !same;
}

bool read_places(const char *file, target_t p[KINDS]) {
    char line[512], kind[8], state[4], to[2][32];
    FILE *f = fopen(file, "r");
    bool ok = f;
    memset(p, 0, KINDS * sizeof *p); // also what lies between the fields: they are compared as a whole
    while (ok && fgets(line, sizeof line, f)) {
        target_t q;
        int k = 0;
        memset(&q, 0, sizeof q);
        ok = sscanf(line, "%7s %u %3s %31s %31s %255[^\n]", kind, &q.number, state, to[0], to[1], q.key) == 6;
        while (ok && k < KINDS && strcmp(kind, kinds[k])) k++;
        if (!ok || !(ok = k < KINDS && (!strcmp(state, "on") || !strcmp(state, "off")))) break;
        q.given = true;
        q.on = !strcmp(state, "on");
        if (!strcmp(q.key, "-")) memset(q.key, 0, sizeof q.key);
        for (int i = 0; i < 2; i++)
            if (strcmp(to[i], "-") && !read_group(to[i], &q.to[i])) ok = false;
        if (q.on && !q.to[0].sin_port && !q.to[1].sin_port) ok = false;
        p[k] = q;
    }
    if (f) fclose(f);
    return ok;
}
