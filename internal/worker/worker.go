// Package worker runs transcode jobs from the durable queue.
package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"undertow/internal/blob"
	"undertow/internal/media"
	"undertow/internal/store"
)

const (
	lease       = time.Minute
	heartbeat   = lease / 3
	jobTimeout  = 30 * time.Minute
	maxAttempts = 4
)

type Pool struct {
	store *store.Store
	blobs blob.Store
	log   *slog.Logger
	wake  chan struct{}

	Succeeded, Failed, Retried atomic.Int64
	BusyMillis                 atomic.Int64
}

func New(s *store.Store, b blob.Store, log *slog.Logger) *Pool {
	return &Pool{store: s, blobs: b, log: log, wake: make(chan struct{}, 1)}
}

// Wake makes an idle worker look for work now. It is only a hint: the queue
// lives in the database, and polling finds the job even if the hint is lost.
func (p *Pool) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run blocks until ctx is cancelled and all workers have stopped.
func (p *Pool) Run(ctx context.Context, workers int) {
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() { p.loop(ctx) })
	}
	wg.Wait()
}

func (p *Pool) loop(ctx context.Context) {
	for ctx.Err() == nil {
		job, err := p.store.ClaimJob(ctx, lease)
		if err == nil {
			p.Wake() // there may be more; let a sibling check
			p.handle(ctx, job)
			continue
		}
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			p.log.Error("claim job", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-time.After(time.Second):
		}
	}
}

func (p *Pool) handle(parent context.Context, job store.Job) {
	log := p.log.With("track", job.TrackID, "attempt", job.Attempt)
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, jobTimeout)
	defer cancel()
	go p.keepAlive(ctx, cancel, job, log)

	res, err := p.process(ctx, job)
	p.BusyMillis.Add(time.Since(start).Milliseconds())
	// Record the outcome even while shutting down, so the job restarts at
	// once instead of waiting for its lease to run out.
	done, stop := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer stop()

	switch {
	case err == nil:
		err = p.store.CompleteJob(done, job, res)
		if err == nil {
			p.Succeeded.Add(1)
			log.Info("transcoded", "took", time.Since(start).Round(time.Millisecond), "audio", time.Duration(res.DurationMS)*time.Millisecond, "lufs", res.Loudness)
		}
	case parent.Err() != nil:
		log.Info("shutting down, returning job to queue")
		err = p.store.RetryJob(done, job, 0)
	case errors.Is(err, media.ErrUnsupported):
		p.Failed.Add(1)
		log.Warn("rejected upload", "err", err)
		err = p.store.FailJob(done, job, "This file could not be read as audio. Try WAV, FLAC, MP3, AAC or OGG, up to 3 hours long.")
	case job.Attempt >= maxAttempts:
		p.Failed.Add(1)
		log.Error("giving up", "err", err)
		err = p.store.FailJob(done, job, "Processing failed on our side. Please upload the track again.")
	default:
		p.Retried.Add(1)
		wait := time.Second << (2 * job.Attempt) // 4s, 16s, 64s
		log.Warn("will retry", "err", err, "in", wait)
		err = p.store.RetryJob(done, job, wait)
	}
	if err != nil {
		log.Error("record job outcome", "err", err)
	}
}

// keepAlive extends the lease while the job runs, and aborts the job if the
// lease has already passed to someone else.
func (p *Pool) keepAlive(ctx context.Context, cancel context.CancelFunc, job store.Job, log *slog.Logger) {
	t := time.NewTicker(heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := p.store.ExtendLease(ctx, job, lease); errors.Is(err, store.ErrLeaseLost) {
				log.Warn("lease lost, abandoning job")
				cancel()
				return
			}
		}
	}
}

func (p *Pool) process(ctx context.Context, job store.Job) (store.Result, error) {
	var res store.Result
	dir, err := os.MkdirTemp("", "undertow-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)

	src := filepath.Join(dir, "source")
	if err := p.fetch(ctx, job.SourceKey, src); err != nil {
		return res, err
	}
	if _, err := media.Probe(ctx, src); err != nil {
		return res, err
	}
	a, err := media.Analyze(ctx, src)
	if err != nil {
		return res, err
	}
	out := filepath.Join(dir, "hls")
	if err := os.Mkdir(out, 0o755); err != nil {
		return res, err
	}
	if err := media.Transcode(ctx, src, out); err != nil {
		return res, err
	}

	// Each attempt writes under a fresh version, so files are never
	// overwritten and can be cached for ever.
	version := store.NewID()
	files, err := media.Files(out)
	if err != nil {
		return res, err
	}
	for _, name := range files {
		if err := p.push(ctx, filepath.Join(out, filepath.FromSlash(name)), "hls/"+job.TrackID+"/"+version+"/"+name); err != nil {
			return res, err
		}
	}
	return store.Result{Version: version, DurationMS: a.Duration.Milliseconds(), Loudness: a.Loudness, Peaks: a.Peaks}, nil
}

func (p *Pool) fetch(ctx context.Context, key, dst string) error {
	in, err := p.blobs.Open(ctx, key)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func (p *Pool) push(ctx context.Context, src, key string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return p.blobs.Put(ctx, key, f)
}
