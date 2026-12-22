// Streamserver receives TV channels over multicast and offers them as HLS,
// WebRTC, RTMP and SRT, with a web interface for everything.
package main

import (
	"context"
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

	engine := &Engine{store: store, dir: *dataDir}
	engineProc, err := engine.start(work)
	if err != nil {
		log.Fatal(err)
	}
	manager := newManager(work, store, engine, previews)
	manager.detectEncoders()
	manager.apply()

	_, port, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatalf("-listen: %v", err)
	}
	cluster := newCluster(store, engine, manager, port)
	go cluster.run(work)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           (&Server{store: store, manager: manager, cluster: cluster, sessions: map[string]time.Time{}}).handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("web interface on %s", *listen)
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			log.Print(err)
			stop()
		}
	}()
	<-ctx.Done()
	srv.Close()
	manager.stopAll()
	engineProc.stop()
}
