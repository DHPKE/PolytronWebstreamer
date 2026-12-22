package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Engine runs MediaMTX, which hands the streams to viewers. Nothing outside
// this file knows which engine is used.
type Engine struct {
	store  *Store
	certs  *Certs
	dir    string
	client http.Client
}

const (
	engineAPI    = "127.0.0.1:9997"
	engineRTSP   = "127.0.0.1:8554"
	engineHLS    = "127.0.0.1:8888"
	engineWebRTC = "127.0.0.1:8889"
	portRTSPS    = 8322 // edges fetch channels here; plain RTSP stays on this machine
	portRTMP     = 1935
	portSRT      = 8890
	portWebRTC   = 8189
	engineUser   = "internal"
)

// Each channel has two engine paths. WebRTC needs Opus sound, the others need AAC.
func mainPath(id string) string { return "live/" + id }
func rtcPath(id string) string  { return "rtc/" + id }

func (e *Engine) internalURL(path string) string {
	return fmt.Sprintf("rtsp://%s:%s@%s/%s", engineUser, e.store.get().EngineSecret, engineRTSP, path)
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
	srv := &http.Server{Handler: http.HandlerFunc(e.authorize), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })

	conf := fmt.Sprintf(`# Written by the server on every start. Changes made here are lost.
logLevel: warn
authMethod: http
authHTTPAddress: http://%s/
api: true
apiAddress: %s
rtsp: true
rtspAddress: %s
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
hlsSegmentCount: 6
hlsSegmentDuration: 1s
webrtc: true
webrtcAddress: %s
webrtcLocalUDPAddress: :%d
webrtcLocalTCPAddress: :%d
webrtcAdditionalHosts: %s
srt: true
srtAddress: :%d
moq: false
paths:
  all_others:
`, ln.Addr(), engineAPI, engineRTSP, portRTSPS, yamlString(crt), yamlString(key), portRTMP, engineHLS, engineWebRTC,
		portWebRTC, portWebRTC, publicHosts(e.store.get()), portSRT)
	file := filepath.Join(e.dir, "mediamtx.yml")
	if err := os.WriteFile(file, []byte(conf), 0o600); err != nil {
		return nil, err
	}
	return startProc(ctx, procSpec{
		key:     "engine",
		label:   "engine",
		command: func(context.Context) (string, []string, error) { return *mediamtxPath, []string{file}, nil },
		// MediaMTX logs to stdout.
		onStdout: func(r io.Reader) { io.Copy(os.Stderr, r) },
	}), nil
}

// authorize answers MediaMTX for every viewer. It is what makes the output switches work.
func (e *Engine) authorize(w http.ResponseWriter, r *http.Request) {
	var q authRequest
	if json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !mayUse(e.store.get(), q) {
		w.WriteHeader(http.StatusUnauthorized)
	}
}

type authRequest struct{ User, Password, IP, Action, Path, Protocol string }

func mayUse(cfg Config, q authRequest) bool {
	// The internal password never leaves this machine.
	if q.User == engineUser {
		ip := net.ParseIP(q.IP)
		return ip != nil && ip.IsLoopback() && subtle.ConstantTimeCompare([]byte(q.Password), []byte(cfg.EngineSecret)) == 1
	}
	if q.Action != "read" {
		return false
	}
	if q.Protocol == "rtsp" || q.Protocol == "rtsps" {
		return edgeMayRead(cfg, q.User, q.Password, q.Path)
	}
	return allowed(cfg, q.Path, q.Protocol)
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
		case "webrtc":
			return kind == "rtc" && c.Outputs.WebRTC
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

// setPublicHost changes the WebRTC address without restarting the engine.
func (e *Engine) setPublicHost(ctx context.Context) error {
	var hosts []string
	json.Unmarshal([]byte(publicHosts(e.store.get())), &hosts)
	if hosts == nil {
		hosts = []string{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return e.send(ctx, "PATCH", "/config/global/patch", map[string]any{"webrtcAdditionalHosts": hosts}, nil)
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
	ID    string `json:"id"`
	Path  string `json:"path"`
	State string `json:"state"`
}

var viewerLists = map[string]string{
	"hls": "/hls/sessions", "webrtc": "/webrtc/sessions", "rtmp": "/rtmp/conns", "srt": "/srt/conns",
}

func (e *Engine) viewers(ctx context.Context, protocol string) ([]viewer, error) {
	var all []viewer
	for page := 0; ; page++ {
		var res struct {
			PageCount int      `json:"pageCount"`
			Items     []viewer `json:"items"`
		}
		if err := e.call(ctx, "GET", fmt.Sprintf("%s/list?itemsPerPage=1000&page=%d", viewerLists[protocol], page), &res); err != nil {
			return nil, err
		}
		for _, v := range res.Items {
			if v.State == "" || v.State == "read" {
				all = append(all, v)
			}
		}
		if page+1 >= res.PageCount {
			return all, nil
		}
	}
}

// dropForbidden disconnects viewers whose format was just switched off.
func (e *Engine) dropForbidden(ctx context.Context) {
	cfg := e.store.get()
	for protocol, base := range viewerLists {
		list, err := e.viewers(ctx, protocol)
		if err != nil {
			continue
		}
		for _, v := range list {
			if !allowed(cfg, v.Path, protocol) {
				e.call(ctx, "POST", base+"/kick/"+v.ID, nil)
			}
		}
	}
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
