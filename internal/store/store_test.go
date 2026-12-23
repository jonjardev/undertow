package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	. "undertow/internal/store"
	"undertow/internal/store/storetest"
)

func open(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	s := storetest.Open(t)
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	return s, &now
}

func addTrack(t *testing.T, s *Store) string {
	t.Helper()
	id := NewID()
	if err := s.CreateTrack(t.Context(), id, "t", "a", "src/"+id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestConcurrentWorkersNeverShareAJob(t *testing.T) {
	s, _ := open(t)
	const jobs = 20
	for range jobs {
		addTrack(t, s)
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				j, err := s.ClaimJob(context.Background(), time.Minute)
				if errors.Is(err, ErrNotFound) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				seen[j.TrackID]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != jobs {
		t.Fatalf("claimed %d distinct jobs, want %d", len(seen), jobs)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("job %s claimed %d times", id, n)
		}
	}
}

func TestCrashedWorkerIsReplacedAndFencedOff(t *testing.T) {
	s, now := open(t)
	ctx := t.Context()
	id := addTrack(t, s)
	stale, err := s.ClaimJob(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimJob(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job handed out twice under a live lease: %v", err)
	}

	*now = now.Add(2 * time.Minute)
	fresh, err := s.ClaimJob(ctx, time.Minute)
	if err != nil {
		t.Fatalf("expired lease was not reclaimed: %v", err)
	}
	if fresh.Attempt != 2 {
		t.Errorf("attempt = %d, want 2", fresh.Attempt)
	}
	// The first worker was only paused. It must not overwrite the second.
	if err := s.CompleteJob(ctx, stale, Result{Version: "stale"}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale worker was allowed to publish: %v", err)
	}
	if err := s.CompleteJob(ctx, fresh, Result{Version: "fresh", Peaks: []int{1}}); err != nil {
		t.Fatal(err)
	}
	tr, err := s.Track(ctx, id)
	if err != nil || tr.Version != "fresh" || tr.Status != StatusReady {
		t.Fatalf("track = %+v, %v", tr, err)
	}
}

func TestRetryWaitsForBackoff(t *testing.T) {
	s, now := open(t)
	ctx := t.Context()
	addTrack(t, s)
	j, _ := s.ClaimJob(ctx, time.Minute)
	if err := s.RetryJob(ctx, j, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimJob(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job ran before its backoff: %v", err)
	}
	*now = now.Add(11 * time.Second)
	if _, err := s.ClaimJob(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestPlayCountsOnceAndNotEarly(t *testing.T) {
	s, now := open(t)
	ctx := t.Context()
	id := addTrack(t, s)
	j, _ := s.ClaimJob(ctx, time.Minute)
	s.CompleteJob(ctx, j, Result{Version: "v", DurationMS: 180_000})
	stream, err := s.CreateStream(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CountPlay(ctx, stream); !errors.Is(err, ErrTooEarly) {
		t.Fatalf("instant play accepted: %v", err)
	}
	*now = now.Add(31 * time.Second)
	var wg sync.WaitGroup
	for range 8 { // client retries can overlap
		wg.Go(func() {
			if err := s.CountPlay(ctx, stream); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if tr, _ := s.Track(ctx, id); tr.Plays != 1 {
		t.Fatalf("plays = %d, want 1", tr.Plays)
	}
}

func TestPagingIsStableWhenTracksArrive(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	for range 5 {
		addTrack(t, s)
		time.Sleep(2 * time.Millisecond) // distinct UUIDv7 timestamps
	}
	first, _ := s.Tracks(ctx, "", 3)
	addTrack(t, s) // arrives between page loads
	second, _ := s.Tracks(ctx, first[2].ID, 3)
	seen := map[string]bool{}
	for _, tr := range append(first, second...) {
		if seen[tr.ID] {
			t.Fatalf("track %s appeared on both pages", tr.ID)
		}
		seen[tr.ID] = true
	}
	if len(seen) != 5 {
		t.Fatalf("saw %d tracks, want 5", len(seen))
	}
}
