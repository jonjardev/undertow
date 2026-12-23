// Command server runs the API, the media origin and the transcode workers.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"cloud.google.com/go/storage"

	"undertow/internal/api"
	"undertow/internal/blob"
	"undertow/internal/media"
	"undertow/internal/signing"
	"undertow/internal/store"
	"undertow/internal/worker"
	"undertow/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "undertow:", err)
		os.Exit(1)
	}
}

func run() error {
	defaultAddr := "127.0.0.1:8080"
	// Listen on all interfaces only on Cloud Run, which sets K_SERVICE. Other
	// tools set PORT too, and there it would open a login-free app to the network.
	if port := os.Getenv("PORT"); port != "" && os.Getenv("K_SERVICE") != "" {
		defaultAddr = ":" + port
	}
	addr := flag.String("addr", defaultAddr, "listen address")
	data := flag.String("data", "data", "directory for local state; unused parts are skipped when DATABASE_URL and MEDIA_BUCKET are set")
	maxUpload := flag.Int64("max-upload-mb", 1024, "largest accepted upload")
	workers := flag.Int("workers", max(1, runtime.NumCPU()/4), "concurrent transcodes")
	ttl := flag.Duration("url-ttl", time.Hour, "minimum lifetime of a signed media URL")
	throttle := flag.Int("throttle-kbps", 0, "slow each media response to demonstrate bitrate switching")
	flag.Parse()
	if *ttl < time.Second || *workers < 1 || *maxUpload < 1 {
		return errors.New("-url-ttl must be at least 1s; -workers and -max-upload-mb at least 1")
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := media.CheckTools(); err != nil {
		return err
	}
	key, err := signingKey(*data)
	if err != nil {
		return err
	}
	st, err := openStore(*data)
	if err != nil {
		return err
	}
	defer st.Close()
	blobs, err := openBlobs(context.Background(), *data)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool := worker.New(st, blobs, log)
	workersDone := make(chan struct{})
	go func() { pool.Run(ctx, *workers); close(workersDone) }()

	app := &api.Server{Store: st, Blobs: blobs, Signer: signing.New(key, *ttl), Pool: pool, Web: web.Files, Log: log, MaxUpload: *maxUpload << 20, ThrottleKbps: *throttle}
	srv := &http.Server{
		Addr:    *addr,
		Handler: app.Handler(),
		// No overall read or write timeout: long uploads are legitimate.
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Cloud Run caps HTTP/1 requests at 32 MiB. Accepting HTTP/2 without TLS,
	// which Cloud Run terminates, lifts that cap for uploads.
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "url", "http://"+*addr, "workers", *workers)

	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
		log.Info("shutting down")
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = srv.Shutdown(grace)
	}
	<-workersDone
	return err
}

func openStore(data string) (*store.Store, error) {
	if url := os.Getenv("DATABASE_URL"); url != "" {
		return store.Open(url) // the password comes from PGPASSWORD
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(data, "undertow.db"))
}

func openBlobs(ctx context.Context, data string) (blob.Store, error) {
	if bucket := os.Getenv("MEDIA_BUCKET"); bucket != "" {
		client, err := storage.NewClient(ctx)
		if err != nil {
			return nil, err
		}
		return blob.NewGCS(client, bucket), nil
	}
	return blob.NewFS(filepath.Join(data, "blobs"))
}

// signingKey reads UNDERTOW_SIGNING_KEY, or creates a local key on first run
// so that links survive a restart without a secret living in the source.
func signingKey(data string) ([]byte, error) {
	if k := os.Getenv("UNDERTOW_SIGNING_KEY"); k != "" {
		if len(k) < 32 {
			return nil, errors.New("UNDERTOW_SIGNING_KEY must be at least 32 characters")
		}
		return []byte(k), nil
	}
	if os.Getenv("DATABASE_URL") != "" {
		// Instances with different keys would reject each other's links.
		return nil, errors.New("UNDERTOW_SIGNING_KEY is required when DATABASE_URL is set")
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(data, "signing.key")
	if k, err := os.ReadFile(path); err == nil && len(k) >= 32 {
		return k, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k := make([]byte, 32)
	rand.Read(k)
	return k, os.WriteFile(path, k, 0o600)
}
