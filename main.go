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
	previews := filepath.Join(*dataDir, "previews")
	os.RemoveAll(previews)
	if err := os.MkdirAll(previews, 0o750); err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Programs get their own context, so channels stop before the engine does.
	work, stopWork := context.WithCancel(context.Background())
	defer stopWork()

	engine := &Engine{store: store, certs: certs, dir: *dataDir}
	engineProc, err := engine.start(work)
	if err != nil {
		log.Fatal(err)
	}
	manager := newManager(work, store, engine, previews)
	manager.detectEncoders()
	if err := setupNDIConfig(*dataDir, store.get()); err != nil {
		log.Printf("NDI settings: %v", err)
	}
	detectNDI(work)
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

	handler := (&Server{store: store, manager: manager, cluster: cluster, certs: certs, announcer: announcer, sessions: map[string]time.Time{}}).handler()
	servers := []*http.Server{{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}}
	if tlsListener != nil {
		servers = append(servers, &http.Server{Addr: *listenTLS, Handler: handler, ReadHeaderTimeout: 10 * time.Second,
			TLSConfig: &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12}})
	}
	for _, srv := range servers {
		go func() {
			var err error
			if srv.TLSConfig != nil {
				log.Printf("web interface over HTTPS on %s", srv.Addr)
				err = srv.ServeTLS(tlsListener, "", "")
			} else {
				log.Printf("web interface on %s", srv.Addr)
				err = srv.ListenAndServe()
			}
			if err != http.ErrServerClosed {
				log.Print(err)
				stop()
			}
		}()
	}
	<-ctx.Done()
	for _, srv := range servers {
		srv.Close()
	}
	manager.stopAll()
	stopAnnouncing()
	<-announcing
	announcer.close() // receivers drop the channels from their lists
	engineProc.stop()
}
