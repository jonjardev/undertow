// Package store holds all relational state: tracks, the transcode queue,
// playback sessions and comments.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

var (
	ErrNotFound  = errors.New("not found")
	ErrLeaseLost = errors.New("job lease lost")
	ErrTooEarly  = errors.New("not enough listening time has passed")
)

const (
	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
)

type Track struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Artist     string    `json:"artist"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	Loudness   float64   `json:"loudness_lufs"`
	Peaks      []int     `json:"peaks"`
	Plays      int64     `json:"plays"`
	Comments   int64     `json:"comments"`
	CreatedAt  time.Time `json:"created_at"`
	Version    string    `json:"-"`
	SourceKey  string    `json:"-"`
}

type Comment struct {
	ID        string    `json:"id"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	AtMS      int64     `json:"at_ms"`
	CreatedAt time.Time `json:"created_at"`
}

type Job struct {
	TrackID   string
	SourceKey string
	Token     string // fencing token: only the current lease holder may finish the job
	Attempt   int
}

// Result is what a successful transcode publishes.
type Result struct {
	Version    string
	DurationMS int64
	Loudness   float64
	Peaks      []int
}

type Store struct {
	db       *sql.DB
	postgres bool
	now      func() time.Time
}

// Open connects to Postgres when given a postgres:// URL, and otherwise treats
// target as the path of a SQLite file.
func Open(target string) (*Store, error) {
	if strings.HasPrefix(target, "postgres://") {
		return openPostgres(target)
	}
	return openSQLite(target)
}

func openPostgres(dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	// Small Cloud SQL tiers allow about 25 connections in total, and several
	// app instances share them.
	db.SetMaxOpenConns(5)
	db.SetConnMaxIdleTime(5 * time.Minute)
	s := &Store{db: db, postgres: true, now: time.Now}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		// CREATE TABLE IF NOT EXISTS is not safe to race, and instances may start together.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(7236001)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, schema)
		return err
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return s, nil
}

// q adapts a query written with ? placeholders to the database in use.
// Queries here never contain a literal question mark.
func (s *Store) q(query string) string {
	if !s.postgres {
		return query
	}
	parts := strings.Split(query, "?")
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteString("$" + strconv.Itoa(i))
		}
		b.WriteString(part)
	}
	return b.String()
}

func openSQLite(path string) (*Store, error) {
	q := url.Values{"_pragma": {"journal_mode(WAL)", "busy_timeout(5000)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db, now: time.Now}, nil
}

// SetClock replaces the time source, for tests.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func (s *Store) Close() error                   { return s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// NewID returns a UUIDv7. IDs sort by creation time, so the primary key doubles
// as the feed order and the pagination cursor.
func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().UnixMilli()))
	copy(b[:6], ts[2:])
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTrack inserts the track and its transcode job in one transaction. With
// a separate message broker, a crash between the two writes would strand the
// upload in "processing" for ever.
func (s *Store) CreateTrack(ctx context.Context, id, title, artist, sourceKey string) error {
	now := s.now().UnixMilli()
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO tracks(id,title,artist,source_key,status,created_at) VALUES(?,?,?,?,?,?)`),
			id, title, artist, sourceKey, StatusProcessing, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.q(`INSERT INTO jobs(track_id,run_at) VALUES(?,?)`), id, now)
		return err
	})
}

const trackCols = `SELECT id,title,artist,status,error,duration_ms,loudness,peaks,plays,
	(SELECT count(*) FROM comments c WHERE c.track_id=tracks.id),created_at,version,source_key FROM tracks`

func scanTrack(r interface{ Scan(...any) error }) (Track, error) {
	var t Track
	var peaks string
	var created int64
	err := r.Scan(&t.ID, &t.Title, &t.Artist, &t.Status, &t.Error, &t.DurationMS, &t.Loudness, &peaks, &t.Plays, &t.Comments, &created, &t.Version, &t.SourceKey)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	t.CreatedAt = time.UnixMilli(created).UTC()
	return t, json.Unmarshal([]byte(peaks), &t.Peaks)
}

func (s *Store) Track(ctx context.Context, id string) (Track, error) {
	return scanTrack(s.db.QueryRowContext(ctx, s.q(trackCols+` WHERE id=?`), id))
}

// Tracks returns newest first. before is the last ID of the previous page.
// Keyset pagination costs the same on every page and does not skip or repeat
// rows when new uploads arrive mid-scroll, unlike OFFSET.
func (s *Store) Tracks(ctx context.Context, before string, limit int) ([]Track, error) {
	rows, err := s.db.QueryContext(ctx, s.q(trackCols+` WHERE (?='' OR id<?) ORDER BY id DESC LIMIT ?`), before, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Track{}
	for rows.Next() {
		t, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ClaimJob leases the oldest runnable job, or returns ErrNotFound. A job whose
// worker died becomes runnable again when its lease runs out.
func (s *Store) ClaimJob(ctx context.Context, lease time.Duration) (Job, error) {
	now := s.now()
	j := Job{Token: NewID()}
	// SQLite allows one writer at a time. Postgres needs telling to skip rows
	// that another worker is claiming right now.
	lock := ""
	if s.postgres {
		lock = "FOR UPDATE SKIP LOCKED"
	}
	err := s.db.QueryRowContext(ctx, s.q(`
		UPDATE jobs SET token=?, lease_until=?, attempts=attempts+1
		WHERE track_id=(SELECT track_id FROM jobs WHERE run_at<=? AND lease_until<=? ORDER BY run_at LIMIT 1 `+lock+`)
		RETURNING track_id, attempts, (SELECT source_key FROM tracks WHERE id=track_id)`),
		j.Token, now.Add(lease).UnixMilli(), now.UnixMilli(), now.UnixMilli()).Scan(&j.TrackID, &j.Attempt, &j.SourceKey)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	return j, err
}

func (s *Store) ExtendLease(ctx context.Context, j Job, lease time.Duration) error {
	return fenced(s.db.ExecContext(ctx, s.q(`UPDATE jobs SET lease_until=? WHERE track_id=? AND token=?`),
		s.now().Add(lease).UnixMilli(), j.TrackID, j.Token))
}

// CompleteJob makes the new version visible. This is the publish step: media
// files are already uploaded but unreachable until this commits.
func (s *Store) CompleteJob(ctx context.Context, j Job, r Result) error {
	peaks, err := json.Marshal(r.Peaks)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := fenced(tx.ExecContext(ctx, s.q(`DELETE FROM jobs WHERE track_id=? AND token=?`), j.TrackID, j.Token)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.q(`UPDATE tracks SET status=?,error='',version=?,duration_ms=?,loudness=?,peaks=? WHERE id=?`),
			StatusReady, r.Version, r.DurationMS, r.Loudness, string(peaks), j.TrackID)
		return err
	})
}

func (s *Store) RetryJob(ctx context.Context, j Job, after time.Duration) error {
	return fenced(s.db.ExecContext(ctx, s.q(`UPDATE jobs SET run_at=?, lease_until=0, token='' WHERE track_id=? AND token=?`),
		s.now().Add(after).UnixMilli(), j.TrackID, j.Token))
}

// FailJob gives up. reason is shown to the uploader.
func (s *Store) FailJob(ctx context.Context, j Job, reason string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := fenced(tx.ExecContext(ctx, s.q(`DELETE FROM jobs WHERE track_id=? AND token=?`), j.TrackID, j.Token)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.q(`UPDATE tracks SET status=?, error=? WHERE id=?`), StatusFailed, reason, j.TrackID)
		return err
	})
}

func fenced(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrLeaseLost, err)
	}
	return nil
}

func (s *Store) QueueDepth(ctx context.Context) (n int64, err error) {
	err = s.db.QueryRowContext(ctx, s.q(`SELECT count(*) FROM jobs`)).Scan(&n)
	return
}

func (s *Store) CreateStream(ctx context.Context, trackID string) (string, error) {
	id := NewID()
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO streams(id,track_id,issued_at) VALUES(?,?,?)`), id, trackID, s.now().UnixMilli())
	return id, err
}

// CountPlay counts a stream at most once, however often the client retries,
// and only once the listener could really have heard min(30s, half the track).
func (s *Store) CountPlay(ctx context.Context, streamID string) error {
	now := s.now().UnixMilli()
	return s.tx(ctx, func(tx *sql.Tx) error {
		var track string
		var issued, duration, counted int64
		err := tx.QueryRowContext(ctx, s.q(`SELECT s.track_id,s.issued_at,s.counted_at,t.duration_ms FROM streams s JOIN tracks t ON t.id=s.track_id WHERE s.id=?`),
			streamID).Scan(&track, &issued, &counted, &duration)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || counted > 0 {
			return err
		}
		if now-issued < min(30_000, duration/2) {
			return ErrTooEarly
		}
		// Repeat the check in the update: two retries can both have read zero above.
		res, err := tx.ExecContext(ctx, s.q(`UPDATE streams SET counted_at=? WHERE id=? AND counted_at=0`), now, streamID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, s.q(`UPDATE tracks SET plays=plays+1 WHERE id=?`), track)
		return err
	})
}

func (s *Store) AddComment(ctx context.Context, trackID string, c Comment) (Comment, error) {
	c.ID, c.CreatedAt = NewID(), s.now().UTC()
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO comments(id,track_id,author,body,at_ms,created_at) VALUES(?,?,?,?,?,?)`),
		c.ID, trackID, c.Author, c.Body, c.AtMS, c.CreatedAt.UnixMilli())
	return c, err
}

func (s *Store) Comments(ctx context.Context, trackID string) ([]Comment, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT id,author,body,at_ms,created_at FROM comments WHERE track_id=? ORDER BY at_ms,id LIMIT 500`), trackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Comment{}
	for rows.Next() {
		var c Comment
		var created int64
		if err := rows.Scan(&c.ID, &c.Author, &c.Body, &c.AtMS, &created); err != nil {
			return nil, err
		}
		c.CreatedAt = time.UnixMilli(created).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}
