package main

// H.264 and H.265 over TR-10 (VSF TR-10-7 and TR-10-15 parts 2 and 3): how the
// second FFmpeg behind the helper encodes, and the names of profiles and
// levels in descriptions (SDP) and in NMOS (BCP-006-02, BCP-006-03).

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

func isCoded(codec string) bool { return codec == "h264" || codec == "h265" }

// tr10Coders are the encoders that work with these settings ("vaapi|h265"), found once at start.
var tr10Coders = map[string]bool{}

func (m *Manager) detectTR10Coders() {
	if !tr10Ready {
		return
	}
	for _, hw := range m.encoders {
		for _, codec := range []string{"h264", "h265"} {
			f := tr10Format{1280, 720, 50, 1}
			args := tr10Encoder(hw, codec, f, 5000, tr10Look(Program{}))
			ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
			cmd := exec.CommandContext(ctx, *ffmpegPath, args...)
			cmd.Stdin = &zeros{left: 10 * f.W * f.H * 3 / 2}
			if out, err := cmd.Output(); err == nil && len(out) > 100 {
				tr10Coders[hw+"|"+codec] = true
			}
			cancel()
		}
	}
	if len(m.encoders) > 0 {
		log.Printf("TR-10: the graphics chip encodes: %v", slices.Sorted(maps.Keys(tr10Coders)))
	}
}

// zeros is a source of so many zero bytes.
type zeros struct{ left int }

func (z *zeros) Read(b []byte) (int, error) {
	n := min(len(b), z.left)
	if n == 0 {
		return 0, io.EOF
	}
	clear(b[:n])
	z.left -= n
	return n, nil
}

// tr10CodedKbit is the most the encoder delivers.
func tr10CodedKbit(o TR10Output, f tr10Format) int {
	if o.Mbit > 0 {
		return int(o.Mbit * 1000)
	}
	bits := 0.1 // per pixel
	if o.Video == "h265" {
		bits = 0.065
	}
	kbit := float64(f.W*f.H) * float64(f.N) / float64(f.D) * bits / 1000
	return max(int(math.Round(kbit/100))*100, 2000)
}

// tr10WireKbit adds the packets around the pictures; the helper reckons the same (open_coded).
func tr10WireKbit(kbit int) int { return kbit*104/100 + 100 }

type codedLevel struct {
	idc       int     // level_idc or general_level_idc
	size      int     // macroblocks or luma samples of a picture
	perSecond float64 // of the same
	kbit      int     // High profile, or Main tier
}

var h264Levels = []codedLevel{{30, 1620, 40500, 12500}, {31, 3600, 108000, 17500}, {32, 5120, 216000, 25000}, {40, 8192, 245760, 25000},
	{41, 8192, 245760, 62500}, {42, 8704, 522240, 62500}, {50, 22080, 589824, 168750}, {51, 36864, 983040, 300000}, {52, 36864, 2073600, 300000}}
var h265Levels = []codedLevel{{90, 552960, 16588800, 6000}, {93, 983040, 33177600, 10000}, {120, 2228224, 66846720, 12000},
	{123, 2228224, 133693440, 20000}, {150, 8912896, 267386880, 25000}, {153, 8912896, 534773760, 40000}, {156, 8912896, 1069547520, 60000}}

// tr10Level is the lowest level that allows a picture.
func tr10Level(codec string, f tr10Format, kbit int) int {
	list, size := h265Levels, f.W*f.H
	if codec == "h264" {
		list, size = h264Levels, (f.W+15)/16*((f.H+15)/16)
	}
	perSecond := float64(size) * float64(f.N) / float64(f.D)
	for _, l := range list {
		if size <= l.size && perSecond <= l.perSecond && kbit <= l.kbit {
			return l.idc
		}
	}
	return list[len(list)-1].idc
}

// tr10MaxKbit is the most the levels allow.
func tr10MaxKbit(codec string) int {
	if codec == "h264" {
		return h264Levels[len(h264Levels)-1].kbit
	}
	return h265Levels[len(h265Levels)-1].kbit
}

// tr10Encoder are the arguments of the FFmpeg that encodes: raw pictures come
// on its standard input, FLV leaves on its standard output. No picture may
// wait for a later one, and everything a receiver needs to start is repeated
// every second. The rules: colours and rate in the stream, a decoder buffer
// model (HRD) with its timing messages, no B-frames, at most the given bit
// rate. On average it is a fifth less: a key picture takes longer than its
// turn to send, and only so the stream catches up again.
func tr10Encoder(hw, codec string, f tr10Format, kbit int, look colours) []string {
	fps := float64(f.N) / float64(f.D)
	k := func(n int) string { return strconv.Itoa(n) + "k" }
	args := []string{"-v", "error", "-nostdin"}
	level := tr10Level(codec, f, kbit)
	name := codedLevelName(codec, level)
	profile, filter := "high", "format=yuv420p"
	if codec == "h265" {
		profile = "main"
	}
	var enc []string
	switch hw {
	case "vaapi":
		args = append(args, "-vaapi_device", vaapiDevice)
		filter = "format=nv12,hwupload"
		enc = []string{"-c:v", "h264_vaapi", "-sei", "timing+recovery_point"}
		if codec == "h265" {
			enc = []string{"-c:v", "hevc_vaapi"}
		}
		enc = append(enc, "-level", name, "-rc_mode", "VBR", "-async_depth", "1")
	case "nvidia":
		enc = []string{"-c:v", map[string]string{"h264": "h264_nvenc", "h265": "hevc_nvenc"}[codec], "-level", name,
			"-preset", "p2", "-tune", "ull", "-rc", "vbr", "-zerolatency", "1", "-delay", "0"}
	case "intel":
		filter = "format=nv12"
		enc = []string{"-c:v", map[string]string{"h264": "h264_qsv", "h265": "hevc_qsv"}[codec], "-preset", "faster", "-async_depth", "1"}
	default:
		enc = []string{"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-level", name, "-x264-params", "nal-hrd=vbr"}
		if codec == "h265" {
			enc = []string{"-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency",
				"-x265-params", "hrd=1:repeat-headers=1:log-level=error:level-idc=" + name}
		}
	}
	// Raw pictures do not say their colours. FFmpeg would take them for SD and
	// calculate all of them anew: wrong colours, for five times the work.
	filter = look.params() + "," + filter
	clock := fmt.Sprintf("hevc_metadata=tick_rate=%d/%d", f.N, f.D)
	if codec == "h264" {
		clock = fmt.Sprintf("h264_metadata=tick_rate=%d/%d", 2*f.N, f.D)
	}
	args = append(args, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-video_size", fmt.Sprintf("%dx%d", f.W, f.H),
		"-framerate", fmt.Sprintf("%d/%d", f.N, f.D), "-probesize", "32", "-analyzeduration", "0", "-i", "pipe:0", "-vf", filter)
	args = append(args, enc...)
	return append(args, "-profile:v", profile, "-bf", "0", "-g", strconv.Itoa(int(fps+0.5)),
		"-b:v", k(kbit*4/5), "-maxrate", k(kbit), "-bufsize", k(kbit/3),
		"-color_primaries", look.primaries, "-color_trc", look.transfer, "-colorspace", look.matrix, "-color_range", "tv",
		"-fps_mode", "passthrough", "-bsf:v", clock+",dump_extra=freq=keyframe", "-flush_packets", "1", "-f", "flv", "pipe:1")
}

// ---- names of profiles and levels ----

func codedLevelName(codec string, idc int) string {
	if codec == "h265" {
		idc = idc / 3 // 30 times the number
	}
	if idc%10 == 0 {
		return strconv.Itoa(idc / 10)
	}
	return fmt.Sprintf("%d.%d", idc/10, idc%10)
}

// nameCoded fills in profile and level as NMOS calls them. Unknown ones stay empty.
func nameCoded(s *StreamInfo) {
	switch s.Codec {
	case "h264":
		b, err := hex.DecodeString(s.ProfileLevelID)
		if err != nil || len(b) != 3 {
			return
		}
		set := func(n int) bool { return b[1]&(0x80>>n) != 0 } // constraint_setN_flag
		switch b[0] {
		case 66:
			s.Profile = "Baseline"
			if set(1) {
				s.Profile = "BaselineConstrained"
			}
		case 77:
			s.Profile = "Main"
		case 88:
			s.Profile = "Extended"
		case 100:
			switch s.Profile = "High"; {
			case set(4) && set(5):
				s.Profile = "HighConstrained"
			case set(4):
				s.Profile = "HighProgressive"
			}
		case 110:
			s.Profile = "High10"
		case 122:
			s.Profile = "High-422"
		}
		if s.Level = codedLevelName("h264", int(b[2])); b[2] == 9 || b[2] == 11 && set(3) && b[0] < 100 {
			s.Level = "1b"
		}
	case "h265":
		if s.ProfileID == 0 {
			return
		}
		s.Profile = map[int]string{1: "Main", 2: "Main10"}[s.ProfileID]
		s.Level = map[int]string{0: "Main-", 1: "High-"}[s.Tier] + codedLevelName("h265", s.LevelID)
	}
}

// tr10Params are the parameter sets of a description for the helper.
func tr10Params(s StreamInfo) (string, error) {
	var list []string
	for _, v := range []string{s.Sprop, s.SpropVPS, s.SpropSPS, s.SpropPPS} {
		for _, x := range strings.Split(v, ",") { // a comma at the end: the stream has them too
			if x == "" {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(x)
			if err != nil || len(b) < 2 || len(b) > 1000 || len(list) == 12 {
				return "", errors.New("the description (SDP) has no valid parameter sets")
			}
			list = append(list, hex.EncodeToString(b))
		}
	}
	return strings.Join(list, ","), nil
}

// tr10CodedProgram looks at a stream that arrives as H.264 or H.265.
func tr10CodedProgram(ctx context.Context, args []string) (Program, error) {
	cmd := exec.CommandContext(ctx, *tr10BridgePath, append(append([]string{"receive"}, args...), "--", *ffprobePath,
		"-v", "error", "-of", "json=compact=1", "-show_streams", tr10Input)...)
	cmd.WaitDelay = 3 * time.Second
	tail := &tailWriter{}
	cmd.Stderr = tail
	out, _ := cmd.Output()
	var lines []string // without those of the helper
	for _, l := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(l, `{"event"`) {
			lines = append(lines, l)
		}
	}
	var res struct {
		Streams []probeStream `json:"streams"`
	}
	json.Unmarshal([]byte(strings.Join(lines, "\n")), &res)
	p, ok := describe(res.Streams)
	if !ok || p.Width == 0 {
		msg := strings.TrimPrefix(tail.last(), "tr10-bridge: ")
		if msg == "" || strings.Contains(msg, "no signal") {
			msg = "no signal"
		} else if slices.Contains(args, "--video-key") && !strings.HasPrefix(tail.last(), "tr10-bridge: ") {
			msg = "the pictures arrive but cannot be decrypted, the key may be another one"
		}
		return p, errors.New(msg)
	}
	return p, nil
}
