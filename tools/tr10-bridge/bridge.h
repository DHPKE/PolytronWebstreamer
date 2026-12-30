// Shared parts of tr10-bridge: see tr10-bridge.c for what the program does.
#ifndef BRIDGE_H
#define BRIDGE_H
#define SOURCE_PORT 15004 // also in tr10_nmos.go
#include <netinet/in.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>
#include <sys/uio.h>

#define SEC 1000000000LL
#define VIDEO_PT 96
#define AUDIO_PT 97
#define VIDEO_CLOCK 90000
#define AUDIO_CLOCK 48000

typedef struct pep pep_t;

// Where a stream goes to or comes from. With two paths (SMPTE ST 2022-7) the
// same packets take both, each over a network port of its own.
typedef struct {
    struct sockaddr_in to;
    struct in_addr source; // of a received stream, 0 = any
    struct in_addr ifaddr;
    int pt; // of a received stream
} path_t;

typedef struct {
    char codec[8];   // jxs, raw, h264, h265
    char input[12];  // what FFmpeg delivers: yuv420p, yuv422p, yuv422p10le, gbrp; for a receiver of H.264 and H.265 unused
    int w, h, rn, rd;
    bool interlaced;
    double bpp;
    int kbit;        // H.264 and H.265: the most the encoder delivers
    char sampling[17], colorimetry[21], tcs[17], range[13];
    int depth, pt;
    path_t path[2];
    int paths;
    bool fec;        // with error correction, see fec.c
    pep_t *pep;      // NULL: not encrypted
} video_t;

typedef struct {
    int bits, channels, ptime_us, pt;
    char order[64]; // SMPTE2110.(ST)
    path_t path[2];
    int paths;
    bool fec, mapped; // mapped: two channels are chosen, see sound.c
    pep_t *pep;
} audio_t;

typedef struct {
    int ttl, dscp_video, dscp_audio;
    bool two; // there is a second port: what cannot be sent now is tried again, also for a stream with one path
} net_t;

// ---- the internal clock (nanoseconds, TAI) ----
bool clock_open(const char *phc);      // "" or NULL: free running
int64_t clock_tai(void);
int64_t clock_to_mono(int64_t tai);    // the CLOCK_MONOTONIC moment of a clock value
unsigned clock_generation(void);       // counts jumps; after one, count anew from clock_tai()
void sleep_until(int64_t tai);
void realtime(int priority);           // asks for real-time scheduling, goes on without
int64_t mono(void);
int64_t muldiv(int64_t a, int64_t b, int64_t c); // floor(a*b/c) without overflow

// ---- sockets ----
// port_offset: 0 for the packets, 1 for the reports, 2 for the error correction.
// quiet: without a message, because the other path may work.
int open_sender(const net_t *n, const path_t *p, int port_offset, int dscp, bool quiet);
int open_receiver(const path_t *p, int port_offset, bool quiet);

// ---- RTP and RTCP ----
void put16(uint8_t *p, uint32_t v);
void put32(uint8_t *p, uint32_t v);
uint32_t get16(const uint8_t *p);
uint32_t get32(const uint8_t *p);

void info_clock(const char *refclk, const char *mediaclk); // NULL leaves a value; a change raises the block version
size_t video_block(uint8_t *b, const video_t *v, uint16_t ppih, uint16_t plev);
size_t audio_block(uint8_t *b, const audio_t *a);
// Sender report with info block and the media blocks, then SDES with the CNAME.
size_t build_report(uint8_t *b, uint32_t ssrc, int64_t tai, uint32_t rtp, uint32_t packets, uint32_t octets,
                    const uint8_t *media, size_t media_len, const char *cname);
// Reads the sender report at the start of a compound packet.
bool parse_report(const uint8_t *b, size_t n, uint32_t *ssrc, int64_t *tai, uint32_t *rtp);
const char *protection(const uint8_t *report, size_t n, bool privacy);

// ---- two paths (merge.c) ----
#define MERGE_WAIT (12 * SEC / 1000) // class A allows 10 ms between the paths; linkOffset in nmos.go counts it in
typedef struct merge merge_t;
typedef struct {
    void *ctx;
    void (*give)(void *ctx, uint8_t *packet, int len); // in order, each once
    void (*lost)(void *ctx, int count);                // missing on both paths
    void (*restart)(void *ctx, uint32_t ssrc);         // what follows has nothing to do with what was before
} merge_out_t;
// Read by another thread, which may set those from pairs on back to 0.
typedef struct {
    atomic_llong received[2], lost[2], heard[2]; // per path; heard: the moment
    atomic_llong pairs, apart; // packets that came over both, and the time between the two, added up
    atomic_llong late;         // of the pairs: the second copy came too late to help
    atomic_llong foreign;      // of another sender
    atomic_llong missed;       // packets that came when they had been given up, never set back
} merge_stats_t;
merge_t *merge_open(int slots, const int pt[2], merge_out_t out); // slots: a power of 2, at most 16384
void merge_close(merge_t *m);
void merge_in(merge_t *m, int path, const uint8_t *b, int len, int64_t now);
void merge_tick(merge_t *m, int64_t now); // gives up gaps that are too old, call it when both paths were read
bool merge_waits(const merge_t *m);
bool merge_stream(const merge_t *m, uint32_t *ssrc); // the sender it follows
merge_stats_t *merge_stats(merge_t *m);

// ---- error correction (fec.c) ----
#define FEC_HEADER 16 // the packets with the correction are longer by this
#define FEC_PT 99
#define FEC_FAST 32000 // packets a second, from there on the matrix is used
typedef struct fec_tx fec_tx_t;
typedef struct fec_rx fec_rx_t;
fec_tx_t *fec_tx_open(bool each); // each: a copy of every packet, not the matrix
void fec_tx_add(fec_tx_t *f, const struct iovec *io, size_t parts); // a packet as it goes out, the RTP header in the first part
void fec_tx_end(fec_tx_t *f);         // the picture is complete
int fec_tx_after(const fec_tx_t *f);  // the next one goes out after so many packets of the picture; -1: there is none
int fec_tx_room(const fec_tx_t *f);   // so many more packets may go out before the next one is due
struct iovec fec_tx_take(fec_tx_t *f); // valid until the next fec_tx_add
void fec_tx_drop(fec_tx_t *f);
fec_rx_t *fec_rx_open(int slots, int pt);
void fec_rx_close(fec_rx_t *f);
void fec_rx_packet(fec_rx_t *f, const uint8_t *b, int len);
void fec_rx_parity(fec_rx_t *f, const uint8_t *b, int len, int64_t now);
// Gives the packets that were missing and could be worked out, and returns their number.
int fec_rx_repair(fec_rx_t *f, int64_t now, void (*give)(void *ctx, const uint8_t *packet, int len), void *ctx);

// ---- encryption (pep.c) ----
#define PEP_HEADER 20 // the most it adds to a packet
bool pep_available(void);
pep_t *pep_open(const char *path, bool sender); // NULL and a message when the key file cannot be used
size_t pep_clear(const char *codec, const uint8_t *payload, size_t len); // of a payload, how much stays readable
// Puts a packet (RTP header, payload header, data) together, encrypted. Returns its size, 0: it must not be sent.
size_t pep_seal(pep_t *p, bool full, const uint8_t *head, size_t head_len, const uint8_t *data, size_t len, size_t clear, uint8_t *out);
// Decrypts a payload in place. ext: where the header extension starts, 0: there is none. False: leave the packet out.
bool pep_unseal(pep_t *p, const uint8_t *packet, int ext, uint8_t *payload, size_t len, size_t clear);
void pep_gap(pep_t *p); // many packets are missing: wait for a full counter
size_t pep_block(uint8_t *b, const pep_t *p); // the block for the reports, nothing without encryption

// ---- JPEG XS (jxs.c) ----
typedef struct jxs_encoder jxs_encoder;
typedef struct jxs_decoder jxs_decoder;
bool jxs_available(void);
#define JXS_BOXES 60 // bytes of the video support and colour specification boxes
jxs_encoder *jxs_encoder_open(const video_t *v, int threads);
void jxs_encoder_info(const jxs_encoder *e, size_t *bytes, uint16_t *ppih, uint16_t *plev);
// Converts and encodes a picture as FFmpeg delivers it; returns the size at out, 0 on failure.
size_t jxs_encode(jxs_encoder *e, const uint8_t *picture, uint8_t *out, size_t cap);
size_t jxs_boxes(uint8_t *b, const video_t *v, size_t codestream, uint16_t ppih, uint16_t plev);
void jxs_timecode(uint8_t *boxes, int64_t tai, const video_t *v);
typedef struct {
    int w, h, depth;
    char format[8]; // 422, 444, 420
} jxs_info;
// Finds the codestream behind the boxes. NULL when there is none.
const uint8_t *jxs_codestream(const uint8_t *b, size_t n, size_t *len);
bool jxs_look(const uint8_t *codestream, size_t n, jxs_info *info);
jxs_decoder *jxs_decoder_open(const uint8_t *codestream, size_t n, int threads);
// Writes planar pictures: 10 bit little endian for 4:2:2, 8 bit G B R for RGB. stride_lines 2 weaves a field.
bool jxs_decode(jxs_decoder *d, const uint8_t *codestream, size_t n, uint8_t *out, int first_line, int line_step);
void jxs_decoder_close(jxs_decoder *d);

// ---- H.264 and H.265 (codec.c) ----
typedef struct {
    uint8_t head[32];
    uint8_t head_len;
    uint16_t len;
    uint32_t at; // where its data starts in the picture
} packet_t;
typedef struct {
    uint8_t profile_level[3];                                               // H.264
    uint8_t space, tier, profile, level, compatible[4], constraints[6]; // H.265
} coded_info;
typedef struct {
    uint8_t *data;
    size_t len, cap;
    bool open;     // in the middle of a NAL unit
    bool sps, key; // what it contains
} joined_t;
extern size_t coded_room; // payload of a packet
bool is_coded(const video_t *v);
int cut_coded(const video_t *v, const uint8_t *unit, size_t len, packet_t *p, int max);
bool coded_look(const video_t *v, const uint8_t *unit, size_t len, coded_info *c);
size_t coded_block(uint8_t *b, const video_t *v, const coded_info *c);
size_t read_flv(int fd, uint8_t **out, size_t *cap, bool *key);
bool join_coded(const video_t *v, joined_t *j, const uint8_t *payload, size_t n);
size_t ts_size(size_t len);
size_t put_ts(uint8_t *out, bool h265, const uint8_t *data, size_t len, uint64_t pts);

// ---- pictures ----
size_t input_size(const video_t *v);           // bytes of one picture on the pipe
void to_422p10(const uint8_t *in, const video_t *v, uint16_t *y, uint16_t *cb, uint16_t *cr);

// ---- which sound goes where (sound.c) ----
bool sound_map_open(const char *path);
void sound_map(int channels, int from[2]); // the channel for the left and the right now, -1: silence

// ---- FFmpeg (process.c) ----
extern atomic_bool stopping;
double now(void);
bool read_full(int fd, void *buf, size_t n);
bool write_full(int fd, const void *buf, size_t n);
bool start_ffmpeg(char **argv, bool to_child, int ours[2]);
void stop_ffmpeg(void);
// Starts the encoder, which reads pictures from its standard input and writes FLV to its standard output.
bool start_encoder(char **argv, int *in, int *out);
// Waits for FFmpeg; tick is called every 200 ms and may stop it. Returns its exit code.
int wait_ffmpeg(void (*tick)(void));
void emit(const char *format, ...) __attribute__((format(printf, 1, 2))); // one JSON line
void complain(const char *format, ...) __attribute__((format(printf, 1, 2)));

int run_send(const net_t *n, video_t *v, audio_t *a, char **ffmpeg, char **encoder);
// params: parameter sets from the description, with start codes.
int run_receive(video_t *v, audio_t *a, const uint8_t *params, size_t params_len, int argc, char **ffmpeg);
int run_probe(video_t *v, audio_t *a);
#endif
