// Which sound goes where (AMWA IS-08). The server writes a small file such as
// "2 1": the channel for the left and for the right, counted from 1, and 0 for
// silence. It replaces the file when somebody changes that, and the picture
// and the sound go on without a break.
#include "bridge.h"
#include <stdio.h>
#include <unistd.h>

static const char *file;
static struct stat known;
static atomic_int both; // in one value, so that left and right change together

static bool look(void) {
    if (!file_changed(file, &known)) return false;
    FILE *f = fopen(file, "r");
    int left, right;
    bool ok = f && fscanf(f, "%d %d", &left, &right) == 2 && left >= 0 && left <= 64 && right >= 0 && right <= 64;
    if (f) fclose(f);
    if (!ok) return false;
    atomic_store(&both, right << 8 | left);
    return true;
}

static void *keep_looking(void *arg) {
    for (;; usleep(LOOK_US)) look(); // without a good file what was valid stays
    return arg;
}

bool sound_map_open(const char *path) {
    pthread_t t;
    file = path;
    return look() && !pthread_create(&t, NULL, keep_looking, NULL);
}

void sound_map(int channels, int from[2]) {
    int now = atomic_load(&both);
    from[0] = (now & 0xff) - 1;
    from[1] = (now >> 8) - 1;
    for (int k = 0; k < 2; k++)
        if (!file) from[k] = k < channels ? k : -1;
        else if (from[k] >= channels) from[k] = -1;
}
