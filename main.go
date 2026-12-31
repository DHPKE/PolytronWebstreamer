// Streamserver receives TV channels over multicast and offers them as HLS,
// WebRTC, RTMP and SRT, with a web interface for everything.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	listen       = flag.String("listen", ":8080", "address of the web interface")
	listenTLS    = flag.String("listen-tls", ":8443", "address of the web interface over HTTPS, empty for none")
	dataDir      = flag.String("data", "data", "folder for the configuration")
	mediamtxPath = flag.String("mediamtx", "mediamtx", "MediaMTX program")
	ffmpegPath   = flag.String("ffmpeg", "ffmpeg", "FFmpeg program")
	ffprobePath  = flag.String("ffprobe", "ffprobe", "FFprobe program")
)

func main() {
	flag.Parse()
	for _, p := range []*string{mediamtxPath, ffmpegPath, ffprobePath} {
		full, err := exec.LookPath(*p)
		if err != nil {
			log.Fatalf("%s is missing: %v", *p, err)
		}
		*p = full
	}
	store, err := openStore(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	certs, err := loadCerts(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	previews, err := previewFolder(*dataDir)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Programs get their own context, so channels stop before the engine does.
	work, stopWork := context.WithCancel(context.Background())
	defer stopWork()

	engine := newEngine(store, certs, *dataDir)
	engineProc, err := engine.start(work)
	if err != nil {
		log.Fatal(err)
	}
	srtNet.start(store, engine.pathReady)
	go srtNet.run(work)
	manager := newManager(work, store, engine, previews)
	waitForGPU()
	manager.detectEncoders()
	if err := setupNDIConfig(*dataDir, store.get()); err != nil {
		log.Printf("NDI settings: %v", err)
	}
	detectNDI(work)
	detectOMT(work)
	omtNet.useServer(store.get().OMTDiscovery)
	go omtNet.run(work)
	detectTR10(work)
	if err := setupKeyDir(*dataDir); err != nil {
		log.Printf("TR-10: %v", err)
	}
	if err := sounds.setup(*dataDir); err != nil {
		log.Printf("TR-10: %v", err)
	}
	logKeys(store.get())
	manager.detectTR10Coders()
	nmos := newNMOSService(manager, certs, loadLogin(*dataDir))
	nmosCtx, stopNMOS := context.WithCancel(work)
	nmosDone := make(chan struct{})
	go func() { nmos.run(nmosCtx); close(nmosDone) }()
	go ptp.run(work, manager, *dataDir)
	manager.apply()

	_, port, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatalf("-listen: %v", err)
	}
	// A taken HTTPS port must not stop the server; edges then use plain HTTP.
	tlsPort := ""
	var tlsListener net.Listener
	if *listenTLS != "" {
		if tlsListener, err = net.Listen("tcp", *listenTLS); err != nil {
			log.Printf("no HTTPS: %v", err)
		} else {
			_, tlsPort, _ = net.SplitHostPort(tlsListener.Addr().String())
		}
	}
	cluster := newCluster(store, engine, manager, certs, port, tlsPort)
	go cluster.run(work)

	announcer := newAnnouncer(store, manager)
	announceCtx, stopAnnouncing := context.WithCancel(context.Background())
	announcing := make(chan struct{})
	go func() { announcer.run(announceCtx); close(announcing) }()

	web := &Server{store: store, manager: manager, cluster: cluster, certs: certs, announcer: announcer, nmos: nmos, sessions: map[string]time.Time{}}
	handler := web.handler()
	newServer := func(addr string) *http.Server {
		return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			ErrorLog: log.New(calmLog, "", 0)}
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		stopPrograms(manager, engineProc)
		log.Fatal(err)
	}
	servers := []*http.Server{newServer(*listen)}
	if tlsListener != nil {
		srv := newServer(*listenTLS)
		srv.TLSConfig = &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12}
		servers = append(servers, srv)
	}
	for _, srv := range servers {
		go func() {
			var err error
			if srv.TLSConfig != nil {
				log.Printf("web interface over HTTPS on %s", srv.Addr)
				err = srv.ServeTLS(newFairListener(tlsListener), "", "")
			} else {
				log.Printf("web interface on %s", srv.Addr)
				err = srv.Serve(newFairListener(listener))
			}
			if err != http.ErrServerClosed {
				log.Print(err)
				stop()
			}
		}()
	}
	care := &Caretaker{store: store, manager: manager, engine: engine, engineProc: engineProc, cluster: cluster, server: web, previews: previews, end: stop}
	go care.run(work)
	go care.watchClock(work)
	notify("READY=1")
	go watchdog(work, manager, localAddr(listener.Addr()))
	<-ctx.Done()
	notify("STOPPING=1")
	for _, srv := range servers {
		srv.Close()
	}
	stopNMOS()
	manager.stopAll()
	<-nmosDone // the registry has taken us off its list
	stopAnnouncing()
	<-announcing
	announcer.close() // receivers drop the channels from their lists
	engineProc.stop()
}

func stopPrograms(m *Manager, engine *proc) {
	m.stopAll()
	engine.stop()
}

// previewFolder is where FFmpeg writes a new still picture of every channel
// every 2 seconds. In memory (RUNTIME_DIRECTORY, which systemd sets, is a
// folder under /run) that does not wear out the disk.
func previewFolder(dataDir string) (string, error) {
	old := filepath.Join(dataDir, "previews")
	os.RemoveAll(old)
	dir := old
	if run := os.Getenv("RUNTIME_DIRECTORY"); run != "" {
		dir = filepath.Join(run, "previews")
		os.RemoveAll(dir)
	}
	return dir, os.MkdirAll(dir, 0o750)
}

// waitForGPU gives the graphics driver time to load when the machine has just
// been switched on, because the encoders are looked for only once.
func waitForGPU() {
	b, _ := os.ReadFile("/proc/uptime")
	up, _, _ := strings.Cut(string(b), " ")
	if s, err := strconv.ParseFloat(up, 64); err != nil || s > 90 {
		return
	}
	for range 10 {
		if exists(vaapiDevice) || exists("/dev/nvidia0") {
			return
		}
		time.Sleep(time.Second)
	}
}
