package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Program is one TV program inside a stream.
type Program struct {
	Number     int     `json:"number"`
	Name       string  `json:"name"`
	Video      string  `json:"video"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	FPS        float64 `json:"fps"`
	Interlaced bool    `json:"interlaced"`
	BFrames    bool    `json:"bFrames"`
	PixFmt     string  `json:"-"`
	Colour     string  `json:"-"` // the matrix, as FFmpeg calls it; empty when the stream does not say
	Transfer   string  `json:"-"` // PQ or HLG (HDR), otherwise empty
	Audio      string  `json:"audio"`
	Preview    string  `json:"preview,omitempty"`

	videoIndex, audioIndex int
	dolby                  int  // which of the sound tracks is the first one with AC-3 and 48 kHz, counted from 1; 0: none
	ndi                    bool // picture and sound come as two raw inputs from ndi-bridge, omt-bridge or tr10-bridge
	split                  bool // H.264 or H.265 from tr10-bridge, with the sound in a second input
}

type probeStream struct {
	Index      int    `json:"index"`
	CodecName  string `json:"codec_name"`
	CodecType  string `json:"codec_type"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	PixFmt     string `json:"pix_fmt"`
	ColorSpace string `json:"color_space"`
	Transfer   string `json:"color_transfer"`
	FieldOrder string `json:"field_order"`
	BFrames    int    `json:"has_b_frames"`
	SampleRate string `json:"sample_rate"`
	FrameRate  string `json:"avg_frame_rate"`
	RealRate   string `json:"r_frame_rate"`
}

// inputArgs are the ffmpeg options that open an address reliably.
func inputArgs(addr, inputIP string) []string {
	if addr == tr10Scheme {
		return []string{tr10Input}
	}
	if strings.HasPrefix(addr, ndiScheme) {
		return []string{ndiInput} // ndi-bridge puts its inputs here
	}
	if strings.HasPrefix(addr, omtScheme) {
		return []string{omtInput}
	}
	u, err := url.Parse(addr)
	if err != nil {
		return []string{"-i", addr}
	}
	// The network port only chooses where multicast groups are joined. FFmpeg
	// binds a unicast input to localaddr, so there it would shut out senders
	// that reach the server on another port.
	multicast := net.ParseIP(u.Hostname()).IsMulticast()
	switch u.Scheme {
	case "udp":
		q := "fifo_size=50000&overrun_nonfatal=1&buffer_size=4194304&timeout=8000000"
		if inputIP != "" && multicast {
			q += "&localaddr=" + inputIP
		}
		return []string{"-i", addr + "?" + q}
	case "rtp":
		q := "buffer_size=4194304&timeout=8000000"
		if inputIP != "" && multicast {
			q += "&localaddr=" + inputIP
		}
		return []string{"-i", addr + "?" + q}
	case "rtsp":
		return []string{"-rtsp_transport", "tcp", "-timeout", "8000000", "-i", addr}
	case "http", "https":
		return []string{"-rw_timeout", "8000000", "-i", addr}
	}
	return []string{"-i", addr}
}

func probe(ctx context.Context, addr, inputIP string) ([]Program, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if source, ok := strings.CutPrefix(addr, ndiScheme); ok {
		return ndiProbe(ctx, source)
	}
	if source, ok := strings.CutPrefix(addr, omtScheme); ok {
		return omtProbe(ctx, source)
	}
	args := []string{"-v", "error", "-of", "json", "-show_programs", "-show_streams",
		"-analyzeduration", "4000000", "-probesize", "10000000"}
	cmd := exec.CommandContext(ctx, *ffprobePath, append(args, inputArgs(addr, inputIP)...)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	tail := &tailWriter{}
	cmd.Stderr = tail
	runErr := cmd.Run()
	var res struct {
		Programs []struct {
			ID      int               `json:"program_id"`
			Tags    map[string]string `json:"tags"`
			Streams []probeStream     `json:"streams"`
		} `json:"programs"`
		Streams []probeStream `json:"streams"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || len(res.Streams) == 0 {
		for _, quiet := range []string{"timed out", "I/O error", "Input/output error"} {
			if strings.Contains(tail.last(), quiet) {
				return nil, errors.New("no signal")
			}
		}
		if ctx.Err() != nil || runErr == nil {
			return nil, errors.New("no signal")
		}
		// The message repeats the address with internal options, which only confuses.
		msg := tail.last()
		return nil, errors.New("no signal: " + msg[strings.LastIndex(msg, ": ")+1:])
	}
	var list []Program
	for _, p := range res.Programs {
		if g, ok := describe(p.Streams); ok {
			g.Number, g.Name = p.ID, strings.TrimSpace(p.Tags["service_name"])
			list = append(list, g)
		}
	}
	if len(list) == 0 {
		if g, ok := describe(res.Streams); ok {
			list = append(list, g)
		}
	}
	if len(list) == 0 {
		return nil, errors.New("the stream has no video")
	}
	sort.SliceStable(list, func(a, b int) bool { return list[a].Number < list[b].Number })
	return list, nil
}

func describe(streams []probeStream) (Program, bool) {
	g := Program{videoIndex: -1, audioIndex: -1}
	tracks := 0
	for _, s := range streams {
		if s.CodecType == "audio" {
			if tracks++; g.dolby == 0 && s.CodecName == "ac3" && s.SampleRate == "48000" {
				g.dolby = tracks
			}
		}
		switch {
		case s.CodecType == "video" && g.videoIndex < 0:
			g.videoIndex, g.Video, g.Width, g.Height, g.PixFmt = s.Index, s.CodecName, s.Width, s.Height, s.PixFmt
			g.BFrames = s.BFrames > 0
			if s.ColorSpace != "unknown" && s.ColorSpace != "reserved" {
				g.Colour = s.ColorSpace
			}
			g.Transfer = map[string]string{"smpte2084": "PQ", "arib-std-b67": "HLG"}[s.Transfer]
			switch s.FieldOrder {
			case "tt", "bb", "tb", "bt":
				g.Interlaced = true
			}
			if g.FPS = parseRate(s.FrameRate); g.FPS == 0 {
				g.FPS = parseRate(s.RealRate)
			}
		case s.CodecType == "audio" && g.audioIndex < 0:
			g.audioIndex, g.Audio = s.Index, s.CodecName
		}
	}
	return g, g.videoIndex >= 0
}

// colours are FFmpeg's names for what a picture's numbers mean.
type colours struct{ primaries, transfer, matrix string }

func (c colours) params() string {
	return fmt.Sprintf("setparams=range=tv:color_primaries=%s:color_trc=%s:colorspace=%s", c.primaries, c.transfer, c.matrix)
}

// colours of a picture; HD that does not say its own is taken for BT.709, SD for BT.601.
func (p Program) colours() colours {
	switch {
	case p.Colour == "bt2020nc":
		return colours{"bt2020", cmp.Or(map[string]string{"PQ": "smpte2084", "HLG": "arib-std-b67"}[p.Transfer], "bt2020-10"), "bt2020nc"}
	case p.Colour == "bt709" || p.Colour != "bt470bg" && p.Colour != "smpte170m" && p.Height > 576:
		return colours{"bt709", "bt709", "bt709"}
	}
	return colours{"bt470bg", "bt709", "bt470bg"}
}

func (p Program) rgb() bool {
	return strings.Contains(p.PixFmt, "bgr") || strings.Contains(p.PixFmt, "gbr")
}

func parseRate(s string) float64 {
	a, b, _ := strings.Cut(s, "/")
	n, _ := strconv.ParseFloat(a, 64)
	d, _ := strconv.ParseFloat(b, 64)
	if d == 0 {
		return 0
	}
	return n / d
}

func pickProgram(list []Program, number int) (Program, error) {
	if number == 0 {
		return list[0], nil
	}
	for _, p := range list {
		if p.Number == number {
			return p, nil
		}
	}
	return Program{}, fmt.Errorf("program %d is no longer in this stream", number)
}

// snapshot grabs one picture for the list of found streams.
func snapshot(ctx context.Context, addr, inputIP string, p Program) string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := append([]string{"-v", "error", "-nostdin"}, inputArgs(addr, inputIP)...)
	args = append(args, "-map", mapVideo(p), "-frames:v", "1", "-vf", "scale=320:180",
		"-q:v", "6", "-f", "image2pipe", "-c:v", "mjpeg", "pipe:1")
	path, args, err := ffmpegCommand(ctx, addr, false, args)
	if err != nil {
		return ""
	}
	b, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil || len(b) == 0 {
		return ""
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b)
}

func mapVideo(p Program) string {
	if p.Number > 0 {
		return fmt.Sprintf("0:p:%d:v:0", p.Number)
	}
	return "0:v:0"
}

func mapAudio(p Program) string {
	if p.ndi || p.split {
		return "1:a:0"
	}
	if p.Number > 0 {
		return fmt.Sprintf("0:p:%d:a:0", p.Number)
	}
	return "0:a:0"
}

const maxScan = 2048

// expandRange turns "239.1.1.1-20:1234,5000" into single addresses.
func expandRange(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	scheme := "udp"
	if a, b, ok := strings.Cut(s, "://"); ok {
		scheme, s = strings.ToLower(a), strings.TrimPrefix(b, "@")
	}
	if scheme != "udp" && scheme != "rtp" {
		one, err := normalizeInput(scheme + "://" + s)
		if err != nil {
			return nil, err
		}
		return []string{one}, nil
	}
	host, portText, ok := strings.Cut(s, ":")
	if !ok {
		return nil, errors.New("add the port, for example 239.1.1.1:1234")
	}
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return nil, errors.New("use an address such as 239.1.1.1:1234 or a range such as 239.1.1.1-20:1234")
	}
	hosts := []string{""}
	for i, p := range parts {
		lo, hi, err := parseSpan(p, 0, 255)
		if err != nil {
			return nil, errors.New("this address is not valid")
		}
		var next []string
		for _, h := range hosts {
			for n := lo; n <= hi; n++ {
				if len(next) > maxScan {
					return nil, fmt.Errorf("this range is too large, search at most %d addresses at once", maxScan)
				}
				dot := "."
				if i == 0 {
					dot = ""
				}
				next = append(next, h+dot+strconv.Itoa(n))
			}
		}
		hosts = next
	}
	var out []string
	for _, pt := range strings.Split(portText, ",") {
		lo, hi, err := parseSpan(strings.TrimSpace(pt), 1, 65535)
		if err != nil {
			return nil, errors.New("this port is not valid")
		}
		if len(out)+(hi-lo+1)*len(hosts) > maxScan {
			return nil, fmt.Errorf("this range is too large, search at most %d addresses at once", maxScan)
		}
		for port := lo; port <= hi; port++ {
			for _, h := range hosts {
				out = append(out, fmt.Sprintf("%s://%s:%d", scheme, h, port))
			}
		}
	}
	return out, nil
}

func parseSpan(s string, lowest, highest int) (int, int, error) {
	a, b, isSpan := strings.Cut(s, "-")
	lo, err := strconv.Atoi(a)
	if err != nil {
		return 0, 0, err
	}
	hi := lo
	if isSpan {
		if hi, err = strconv.Atoi(b); err != nil {
			return 0, 0, err
		}
	}
	if lo < lowest || hi > highest || hi < lo {
		return 0, 0, errors.New("out of range")
	}
	return lo, hi, nil
}

// hasPackets joins a multicast group and reports whether data arrives.
func hasPackets(ctx context.Context, addr, inputIP string, wait time.Duration) (bool, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return false, err
	}
	ip := net.ParseIP(u.Hostname()).To4()
	port, _ := strconv.Atoi(u.Port())
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), "scan")
	defer f.Close()
	syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	bind := syscall.SockaddrInet4{Port: port}
	if ip.IsMulticast() {
		// Binding to the group keeps out packets for other groups on the same port.
		copy(bind.Addr[:], ip)
	}
	if err := syscall.Bind(fd, &bind); err != nil {
		return false, err
	}
	if ip.IsMulticast() {
		m := syscall.IPMreq{}
		copy(m.Multiaddr[:], ip)
		if l := net.ParseIP(inputIP).To4(); l != nil {
			copy(m.Interface[:], l)
		}
		if err := syscall.SetsockoptIPMreq(fd, syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &m); err != nil {
			return false, fmt.Errorf("cannot join multicast on this network port: %w", err)
		}
	}
	conn, err := net.FilePacketConn(f)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Now()) })
	defer stop()
	conn.SetReadDeadline(time.Now().Add(wait))
	_, _, err = conn.ReadFrom(make([]byte, 2048))
	return err == nil, nil
}

// Found is one address that carries a stream.
type Found struct {
	URL      string    `json:"url"`
	From     string    `json:"from,omitempty"`  // of SRT: the sender
	Local    bool      `json:"local,omitempty"` // and whether it is on a private network
	Programs []Program `json:"programs"`
	Error    string    `json:"error,omitempty"`
}

func scan(ctx context.Context, addrs []string, inputIP string, engine *Engine) ([]Found, error) {
	if err := srtNet.stepAside(engine.store.get().Channels, addrs); err != nil {
		return nil, err
	}
	var alive []string
	if len(addrs) < 2 || strings.HasPrefix(addrs[0], ndiScheme) || strings.HasPrefix(addrs[0], omtScheme) || strings.HasPrefix(addrs[0], srtScheme) {
		// NDI, OMT and SRT sources that were listed are sending.
		alive = addrs
	} else {
		ok := make([]bool, len(addrs))
		errs := make([]error, len(addrs))
		// Kept low because switches limit how many groups one device may join quickly.
		each(len(addrs), 64, func(i int) { ok[i], errs[i] = hasPackets(ctx, addrs[i], inputIP, 2*time.Second) })
		failed := 0
		for i, a := range addrs {
			if ok[i] {
				alive = append(alive, a)
			}
			if errs[i] != nil {
				failed++
			}
		}
		if failed == len(addrs) {
			return nil, errs[0]
		}
	}
	found := make([]Found, len(alive))
	each(len(alive), 4, func(i int) {
		f := Found{URL: alive[i]}
		src, err := f.URL, error(nil)
		if strings.HasPrefix(src, srtScheme) {
			var path string
			path, err = srtNet.look(ctx, src)
			src = engine.internalURL(path)
		}
		if err == nil {
			f.Programs, err = probe(ctx, src, inputIP)
		}
		if err != nil {
			f.Error = err.Error()
		}
		each(len(f.Programs), 2, func(n int) {
			if f.Programs[n].Width > 0 {
				f.Programs[n].Preview = snapshot(ctx, src, inputIP, f.Programs[n])
			}
		})
		found[i] = f
	})
	return found, ctx.Err()
}

// each runs fn for 0..n-1 with a limited number at the same time.
func each(n, limit int, fn func(int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, limit)
	for i := range n {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			fn(i)
			<-slots
		}()
	}
	wg.Wait()
}
