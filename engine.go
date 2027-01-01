package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Engine runs MediaMTX, which hands the streams to viewers. Nothing outside
// this file knows which engine is used.
type Engine struct {
	store        *Store
	certs        *Certs
	dir          string
	checksLogins func(edge string) bool // set by the cluster before anything runs
	client       http.Client            // must have a timeout: the manager waits for its answers

	hostsMu sync.Mutex
	hosts   string // the public addresses the engine was given

	readyMu sync.Mutex
	ready   map[string]bool // paths something publishes to
	readyAt time.Time

	jointMu sync.Mutex
	joint   map[string]*jointChannel // viewers of HLS in several qualities, see qualities.go
}

func newEngine(store *Store, certs *Certs, dir string) *Engine {
	return &Engine{store: store, certs: certs, dir: dir, client: http.Client{Timeout: 5 * time.Second}}
}

const (
	engineAPI    = "127.0.0.1:9997"
	engineRTSP   = "127.0.0.1:8554" // how this machine's programs reach the engine
	portRTSP     = 8554             // RTSP viewers and encoders on the network
	engineHLS    = "127.0.0.1:8888"
	engineWebRTC = "127.0.0.1:8889"
	portRTSPS    = 8322 // edges fetch channels here, with their key
	portRTMP     = 1935
	portSRT      = 8890 // the relay's, see srtin.go
	portWebRTC   = 8189
	engineUser   = "internal"
)

// Each channel has two engine paths. WebRTC needs Opus sound, the others need AAC.
func mainPath(id string) string { return "live/" + id }
func rtcPath(id string) string  { return "rtc/" + id }

func (e *Engine) internalURL(path string) string {
	return fmt.Sprintf("rtsp://%s:%s@%s/%s", engineUser, e.store.get().EngineSecret, engineRTSP, path)
}

// publish is how FFmpeg hands a finished channel to the engine: over RTMP,
// which carries the times of picture and sound. Over RTSP the engine counts
// each of the two from the moment it first arrives, and AAC then was up to
// 0.4 s away from its picture in every output (measured). Only RTSP takes
// other pictures, such as MPEG-2 that a channel set to "never" passes through;
// SRT was tried for them and was no better.
// Without flush_packets FFmpeg gathers 32 KB before it writes: a still picture
// then reached every output in bursts of two seconds (measured).
func (e *Engine) publish(path, video string) []string {
	if video != "h264" && video != "hevc" {
		return []string{"-f", "rtsp", "-rtsp_transport", "tcp", e.internalURL(path)}
	}
	return []string{"-flush_packets", "1", "-flvflags", "no_duration_filesize", "-f", "flv", fmt.Sprintf("rtmp://127.0.0.1:%d/%s?user=%s&pass=%s",
		portRTMP, path, engineUser, e.store.get().EngineSecret)}
}

func (e *Engine) redact(s string) string {
	return strings.ReplaceAll(s, e.store.get().EngineSecret, "***")
}

func (e *Engine) start(ctx context.Context) (*proc, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	crt, key := e.certs.selfFiles()
	srv := &http.Server{Handler: http.HandlerFunc(e.authorize), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })

	// Written each time the engine starts, so it always gets the present
	// settings, and into memory if possible: a disk that can no longer be
	// written must not keep the server off the air.
	dir := e.dir
	if run := os.Getenv("RUNTIME_DIRECTORY"); run != "" {
		dir = run
		os.Remove(filepath.Join(e.dir, "mediamtx.yml"))
	}
	file := filepath.Join(dir, "mediamtx.yml")
	written, inFile := false, "" // by this server: an older file leads the engine to the wrong port
	write := func() error {
		hosts := publicHosts(e.store.get())
		err := writeFile(file, []byte(engineConfig(ln.Addr().String(), crt, key, hosts, e.store.get().EngineSecret)))
		if err != nil && !written {
			return err
		}
		if err != nil {
			calmLog.print("engine", "starting with its last configuration: "+err.Error())
		} else {
			written, inFile = true, hosts
		}
		e.hostsMu.Lock()
		e.hosts = inFile // the caretaker sends what is missing
		e.hostsMu.Unlock()
		return nil
	}
	return startProc(ctx, procSpec{
		key:   "engine",
		label: "engine",
		floor: 1024 * mb, // more with every viewer
		command: func(context.Context) (string, []string, error) {
			return *mediamtxPath, []string{file}, write()
		},
		// MediaMTX logs to stdout.
		onStdout: func(r io.Reader) string { copyLog(r); return "" },
	}), nil
}

// udpBuffer is the room for packets the engine has not read yet. All SRT
// senders share one socket, and with the system's usual 0.2 MB a busy machine
// loses packets. The engine does not start when it is not allowed as much.
func udpBuffer(limitFile string) int {
	b, _ := os.ReadFile(limitFile)
	most, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return min(max(most, 0), 8<<20) // 0: the system's usual size
}

func engineConfig(auth, crt, key, hosts, secret string) string {
	return fmt.Sprintf(`# Written by the server on every start of the engine. Changes made here are lost.
logLevel: warn
authMethod: http
authHTTPAddress: http://%s/
api: true
apiAddress: %s
rtsp: true
rtspAddress: :%d
rtspEncryption: optional
rtspsAddress: :%d
rtspServerCert: %s
rtspServerKey: %s
rtspTransports: [tcp]
rtmp: true
rtmpAddress: :%d
hls: true
hlsAddress: %s
hlsVariant: fmp4
hlsSegmentCount: 10
hlsSegmentDuration: 1s
hlsCDNSecret: %s
webrtc: true
webrtcAddress: %s
webrtcLocalUDPAddress: :%d
webrtcLocalTCPAddress: :%d
webrtcAdditionalHosts: %s
srt: true
srtAddress: %s
udpReadBufferSize: %d
moq: false
paths:
  all_others:
`, auth, engineAPI, portRTSP, portRTSPS, yamlString(crt), yamlString(key), portRTMP, engineHLS, yamlString(secret), engineWebRTC,
		portWebRTC, portWebRTC, hosts, engineSRT, udpBuffer("/proc/sys/net/core/rmem_max"))
}

// copyLog passes the engine's log on, without its own time and stream keys.
func copyLog(r io.Reader) {
	b := bufio.NewReader(r)
	for {
		line, more, err := b.ReadLine()
		if err != nil {
			return
		}
		text := keyPathPattern.ReplaceAllString(engineTime.ReplaceAllString(string(line), ""), "in/***")
		text = viewerKeyText.ReplaceAllString(text, "key=***")
		for more && err == nil {
			_, more, err = b.ReadLine() // the rest of a very long line
		}
		if text = strings.TrimSpace(text); text != "" {
			calmLog.print("engine", text)
		}
	}
}

var engineTime = regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d `)

// authorize answers MediaMTX for every viewer. It is what makes the output switches work.
func (e *Engine) authorize(w http.ResponseWriter, r *http.Request) {
	var q authRequest
	if json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	cfg := e.store.get()
	if edge, ok := strings.CutPrefix(q.User, "edge-"); !mayUse(cfg, q) || ok && q.Query == "" && !e.edgeMayHave(cfg, edge, q.Path) {
		w.WriteHeader(http.StatusUnauthorized)
	}
}

// edgeMayHave keeps a channel with login from edges that would let in anybody.
func (e *Engine) edgeMayHave(cfg Config, edge, path string) bool {
	_, id, _ := strings.Cut(path, "/")
	return !cfg.needsLogin(id) || e.checksLogins(edge)
}

type authRequest struct{ User, Password, IP, Action, Path, Protocol, Query string }

func mayUse(cfg Config, q authRequest) bool {
	// The internal password never leaves this machine.
	if q.User == engineUser {
		ip := net.ParseIP(q.IP)
		// SRT always comes from the relay on this machine, whoever sent it.
		return q.Protocol != "srt" && ip != nil && ip.IsLoopback() && subtle.ConstantTimeCompare([]byte(q.Password), []byte(cfg.EngineSecret)) == 1
	}
	if q.Action == "publish" {
		return mayPublish(cfg, q.Path) || srtNet.looksAt(cfg, strings.TrimPrefix(q.Path, "in/"))
	}
	if q.Action != "read" {
		return false
	}
	if q.Protocol == "rtsp" || q.Protocol == "rtsps" {
		// Edges fetch with their key; viewers of channels that offer RTSP need none.
		return edgeMayRead(cfg, q.User, q.Password, q.Path) || mayWatch(cfg, q.Path, "rtsp", q.Query)
	}
	return mayWatch(cfg, q.Path, q.Protocol, q.Query)
}

// mayPublish lets an encoder send to a pushed channel: the stream key in
// the path in/<key> is the password. The relay sends SRT streams that a
// channel has chosen to such a path too.
func mayPublish(cfg Config, path string) bool { return pushedChannel(cfg, path) != "" }

func pushedChannel(cfg Config, path string) string {
	kind, key, _ := strings.Cut(path, "/")
	if kind != "in" || !pushKeyPattern.MatchString(key) {
		return ""
	}
	for _, c := range cfg.Channels {
		if !c.Enabled {
			continue
		}
		if want, ok := pushedKey(cfg, c.URL); ok && subtle.ConstantTimeCompare([]byte(want), []byte(key)) == 1 {
			return cmp.Or(c.Name, c.ID)
		}
	}
	return ""
}

func allowed(cfg Config, path, protocol string) bool {
	kind, id, _ := strings.Cut(path, "/")
	for _, c := range cfg.Channels {
		if c.ID != id || !c.Enabled {
			continue
		}
		switch protocol {
		case "hls":
			return kind == "live" && c.Outputs.HLS
		case "rtmp":
			return kind == "live" && c.Outputs.RTMP
		case "srt":
			return kind == "live" && c.Outputs.SRT
		case "rtsp":
			return kind == "live" && c.Outputs.RTSP
		case "webrtc":
			return c.Outputs.WebRTC && (kind == "rtc" || c.Qualities && isRTC(kind))
		}
	}
	return false
}

func yamlString(s string) string {
	b, _ := json.Marshal(s) // JSON strings are valid YAML
	return string(b)
}

// publicHosts lists the addresses WebRTC viewers on the internet use: the
// setting on a master, the address for viewers the master gave an edge.
func publicHosts(cfg Config) string {
	host := cfg.PublicHost
	if cfg.Role == "edge" {
		host = ""
		if cfg.Master != nil {
			host = cfg.Master.PublicHost
		}
	}
	if host == "" {
		return "[]"
	}
	return "[" + yamlString(host) + "]"
}

// setPublicHost gives the engine the present WebRTC address without
// restarting it. It does nothing when the engine has it already; the
// caretaker calls it again and again, in case the engine did not answer.
func (e *Engine) setPublicHost(ctx context.Context) error {
	want := publicHosts(e.store.get())
	e.hostsMu.Lock()
	had := e.hosts
	e.hostsMu.Unlock()
	if had == want {
		return nil
	}
	hosts := []string{}
	json.Unmarshal([]byte(want), &hosts)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := e.send(ctx, "PATCH", "/config/global/patch", map[string]any{"webrtcAdditionalHosts": hosts}, nil); err != nil {
		return err
	}
	e.hostsMu.Lock()
	if e.hosts == had { // otherwise the engine started again meanwhile
		e.hosts = want
	}
	e.hostsMu.Unlock()
	return nil
}

func (e *Engine) call(ctx context.Context, method, path string, out any) error {
	return e.send(ctx, method, path, nil, out)
}

func (e *Engine) send(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+engineAPI+"/v3"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(engineUser, e.store.get().EngineSecret)
	res, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("engine answered %s", res.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

type viewer struct {
	ID         string `json:"id"`
	Path       string `json:"path"`
	State      string `json:"state"`
	RemoteAddr string `json:"remoteAddr"`
	Query      string `json:"query"`
	User       string `json:"user"`
	Joint      bool   `json:"isCDN"` // this server asks for all viewers of a quality, see qualities.go
}

var viewerLists = map[string]string{
	"hls": "/hls/sessions", "webrtc": "/webrtc/sessions", "rtmp": "/rtmp/conns", "srt": "/srt/conns",
	"rtsp": "/rtspsessions",
}

// viewers lists who watches with a format. This machine's own programs,
// which read and publish over RTSP, are not viewers.
func (e *Engine) viewers(ctx context.Context, protocol string) ([]viewer, error) {
	list, err := e.sessions(ctx, protocol)
	var res []viewer
	for _, v := range list {
		if (v.State == "" || v.State == "read") && !v.Joint && !(protocol == "rtsp" && isLoopback(v.RemoteAddr)) {
			res = append(res, v)
		}
	}
	return res, err
}

func isLoopback(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sessions lists every connection of a format: viewers, publishers and idle ones.
func (e *Engine) sessions(ctx context.Context, protocol string) ([]viewer, error) {
	return e.list(ctx, viewerLists[protocol])
}

func (e *Engine) list(ctx context.Context, path string) ([]viewer, error) {
	var all []viewer
	for page := 0; ; page++ {
		var res struct {
			PageCount int      `json:"pageCount"`
			Items     []viewer `json:"items"`
		}
		if err := e.call(ctx, "GET", fmt.Sprintf("%s/list?itemsPerPage=1000&page=%d", path, page), &res); err != nil {
			return nil, err
		}
		all = append(all, res.Items...)
		if page+1 >= res.PageCount {
			return all, nil
		}
	}
}

// pathReady tells whether something publishes to an engine path, such as an
// encoder to in/<key>. Every waiting channel asks twice a second, so they
// share the list of all paths. Asking for a single path that does not exist
// would write an error to the engine's log each time.
func (e *Engine) pathReady(ctx context.Context, path string) bool {
	e.readyMu.Lock()
	defer e.readyMu.Unlock()
	if time.Since(e.readyAt) > 400*time.Millisecond {
		ready, err := e.readyPaths(ctx)
		if err != nil {
			return false
		}
		e.ready, e.readyAt = ready, time.Now()
	}
	return e.ready[path]
}

func (e *Engine) readyPaths(ctx context.Context) (map[string]bool, error) {
	ready := map[string]bool{}
	for page := 0; ; page++ {
		var res struct {
			PageCount int `json:"pageCount"`
			Items     []struct {
				Name  string `json:"name"`
				Ready bool   `json:"ready"`
			} `json:"items"`
		}
		if err := e.call(ctx, "GET", fmt.Sprintf("/paths/list?itemsPerPage=1000&page=%d", page), &res); err != nil {
			return nil, err
		}
		for _, p := range res.Items {
			ready[p.Name] = p.Ready
		}
		if page+1 >= res.PageCount {
			return ready, nil
		}
	}
}

// dropForbidden disconnects viewers whose format was switched off or who need
// a login now, and encoders whose stream key was renewed or whose channel was
// deleted. The caretaker calls it again, for those that came in the meantime.
func (e *Engine) dropForbidden(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second) // the manager waits for this
	defer cancel()
	cfg := e.store.get()
	drop := func(protocol, base string) {
		list, _ := e.list(ctx, base)
		for _, v := range list {
			ok := true
			switch v.State {
			case "":
				ok = v.Joint || mayWatch(cfg, v.Path, protocol, v.Query)
			case "publish":
				key, in := strings.CutPrefix(v.Path, "in/")
				ok = !in || mayPublish(cfg, v.Path) || srtNet.looksAt(cfg, key)
			case "read":
				edge, isEdge := strings.CutPrefix(v.User, "edge-") // kickFrom is for those
				ok = isLoopback(v.RemoteAddr) && protocol == "rtsp" || isEdge && findEdge(cfg, edge) != nil && v.Query == "" && e.edgeMayHave(cfg, edge, v.Path) ||
					mayWatch(cfg, v.Path, protocol, v.Query)
			}
			if !ok {
				e.call(ctx, "POST", base+"/kick/"+v.ID, nil)
			}
		}
	}
	for protocol, base := range viewerLists {
		drop(protocol, base)
	}
	drop("rtsp", "/rtspssessions")
}

// countViewers returns viewers per channel and format.
func (e *Engine) countViewers(ctx context.Context) map[string]map[string]int {
	res := map[string]map[string]int{}
	for protocol := range viewerLists {
		list, _ := e.viewers(ctx, protocol)
		for _, v := range list {
			_, id, _ := strings.Cut(v.Path, "/")
			if res[id] == nil {
				res[id] = map[string]int{}
			}
			res[id][protocol]++
		}
	}
	for id, n := range e.jointViewers(time.Now()) {
		if res[id] == nil {
			res[id] = map[string]int{}
		}
		res[id]["hls"] += n
	}
	return res
}

// kickFrom ends what a removed edge is fetching from this master.
func (e *Engine) kickFrom(ctx context.Context, ip string) {
	var res struct {
		Items []struct {
			ID         string `json:"id"`
			RemoteAddr string `json:"remoteAddr"`
		} `json:"items"`
	}
	if ip == "" {
		return
	}
	for _, list := range []string{"/rtspssessions", "/rtspsessions"} {
		res.Items = nil
		if e.call(ctx, "GET", list+"/list?itemsPerPage=1000", &res) != nil {
			continue
		}
		for _, s := range res.Items {
			if host, _, err := net.SplitHostPort(s.RemoteAddr); err == nil && host == ip {
				e.call(ctx, "POST", list+"/kick/"+s.ID, nil)
			}
		}
	}
}
