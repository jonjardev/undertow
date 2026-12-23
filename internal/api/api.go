// Package api is the HTTP surface: a JSON API for metadata and a stateless
// media endpoint for playlists and segments.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"undertow/internal/blob"
	"undertow/internal/signing"
	"undertow/internal/store"
	"undertow/internal/worker"
)

const targetLUFS = -14.0

type Server struct {
	Store  *store.Store
	Blobs  blob.Store
	Signer *signing.Signer
	Pool   *worker.Pool
	Web    fs.FS
	Log    *slog.Logger
	// MaxUpload is the largest accepted upload request, in bytes.
	MaxUpload int64
	// ThrottleKbps slows media responses so bitrate switching can be shown on a
	// fast machine. Zero means full speed.
	ThrottleKbps int

	mediaBytes, mediaRequests, mediaDenied atomic.Int64
	starts, startMillis, rebuffers         atomic.Int64
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/tracks", s.wrap(s.listTracks))
	m.HandleFunc("POST /api/v1/tracks", s.wrap(s.upload))
	m.HandleFunc("GET /api/v1/tracks/{id}", s.wrap(s.getTrack))
	m.HandleFunc("GET /api/v1/tracks/{id}/comments", s.wrap(s.listComments))
	m.HandleFunc("POST /api/v1/tracks/{id}/comments", s.wrap(s.addComment))
	m.HandleFunc("POST /api/v1/tracks/{id}/streams", s.wrap(s.createStream))
	m.HandleFunc("POST /api/v1/streams/{id}/play", s.wrap(s.countPlay))
	m.HandleFunc("POST /api/v1/qoe", s.wrap(s.qoe))
	m.HandleFunc("GET /media/{exp}/{sig}/{track}/{version}/{file...}", s.media)
	m.HandleFunc("GET /healthz", s.health)
	m.HandleFunc("GET /metrics", s.metrics)
	m.Handle("GET /", http.FileServerFS(s.Web))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer") // signed URLs must not leak via Referer
		h.Set("Content-Security-Policy", "default-src 'self'; media-src 'self' blob:; worker-src 'self' blob:; frame-ancestors 'none'")
		m.ServeHTTP(w, r)
	})
}

// apiError is an error whose message is safe and useful to show a client.
type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Message }

func bad(code, msg string) error { return &apiError{http.StatusBadRequest, code, msg} }

// wrap turns returned errors into one consistent JSON shape. Unknown errors
// are logged in full and reported vaguely.
func (s *Server) wrap(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil {
			return
		}
		var e *apiError
		switch {
		case errors.As(err, &e):
		case errors.Is(err, store.ErrNotFound):
			e = &apiError{http.StatusNotFound, "not_found", "There is nothing here."}
		case errors.Is(err, store.ErrTooEarly):
			e = &apiError{http.StatusConflict, "too_early", "Not enough of the track has played yet."}
		default:
			if r.Context().Err() == nil {
				s.Log.Error("request failed", "method", r.Method, "route", r.Pattern, "err", err)
			}
			e = &apiError{http.StatusInternalServerError, "internal", "Something went wrong on our side."}
		}
		reply(w, e.Status, map[string]any{"error": e})
	}
}

func reply(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) // a failure here means the client has gone
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return bad("invalid_json", "The request body is not valid: "+err.Error())
	}
	return nil
}

func text(field, v string, limit int) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", bad("missing_"+field, "Please fill in the "+field+".")
	}
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) || // Postgres text cannot hold NUL
		utf8.RuneCountInString(v) > limit {
		return "", bad("invalid_"+field, fmt.Sprintf("The %s can be at most %d characters.", field, limit))
	}
	return v, nil
}

func (s *Server) listTracks(w http.ResponseWriter, r *http.Request) error {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 50 {
			return bad("invalid_limit", "limit must be between 1 and 50.")
		}
		limit = n
	}
	// Ask for one extra row to learn whether another page exists.
	tracks, err := s.Store.Tracks(r.Context(), r.URL.Query().Get("cursor"), limit+1)
	if err != nil {
		return err
	}
	next := ""
	if len(tracks) > limit {
		tracks = tracks[:limit]
		next = tracks[limit-1].ID
	}
	return reply(w, http.StatusOK, map[string]any{"tracks": tracks, "next_cursor": next})
}

func (s *Server) getTrack(w http.ResponseWriter, r *http.Request) error {
	t, err := s.Store.Track(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, t)
}

// upload streams the file straight to storage, so memory use is flat whatever
// the file size, and answers 202 because transcoding happens later.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) (err error) {
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxUpload)
	mr, err := r.MultipartReader()
	if err != nil {
		return bad("not_multipart", "Send the track as multipart/form-data.")
	}
	id := store.NewID()
	key := "source/" + id
	fields := map[string]string{}
	stored := false
	defer func() {
		if err != nil && stored {
			s.Blobs.Delete(context.WithoutCancel(r.Context()), key)
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			err = &apiError{http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Tracks can be at most %d MB.", s.MaxUpload>>20)}
		}
	}()
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return clientRead(err)
		}
		switch name := part.FormName(); name {
		case "title", "artist":
			b, err := io.ReadAll(io.LimitReader(part, 4<<10))
			if err != nil {
				return clientRead(err)
			}
			fields[name] = string(b)
		case "file":
			if stored {
				return bad("too_many_files", "Send one file per track.")
			}
			if err := s.Blobs.Put(r.Context(), key, part); err != nil {
				return err
			}
			stored = true
		}
	}
	if !stored {
		return bad("missing_file", "Please choose an audio file.")
	}
	title, err := text("title", fields["title"], 120)
	if err != nil {
		return err
	}
	artist, err := text("artist", fields["artist"], 80)
	if err != nil {
		return err
	}
	if err := s.Store.CreateTrack(r.Context(), id, title, artist, key); err != nil {
		return err
	}
	s.Pool.Wake()
	t, err := s.Store.Track(r.Context(), id)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/api/v1/tracks/"+id)
	return reply(w, http.StatusAccepted, t)
}

func clientRead(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return err
	}
	return bad("upload_interrupted", "The upload was cut short. Please try again.")
}

// createStream is the only database read on the playback path. Everything
// after it is served from signed, cacheable files.
func (s *Server) createStream(w http.ResponseWriter, r *http.Request) error {
	t, err := s.Store.Track(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if t.Status != store.StatusReady {
		return &apiError{http.StatusConflict, "not_ready", "This track is not ready to play."}
	}
	id, err := s.Store.CreateStream(r.Context(), t.ID)
	if err != nil {
		return err
	}
	prefix, exp := s.Signer.Prefix(t.ID, t.Version)
	return reply(w, http.StatusCreated, map[string]any{
		"id":      id,
		"hls_url": prefix + "/master.m3u8",
		// A duration, not a timestamp: listeners' clocks are often wrong.
		"expires_in": int(time.Until(exp).Seconds()),
		// Only ever turn loud tracks down. Boosting quiet ones could clip.
		"gain_db": math.Min(0, targetLUFS-t.Loudness),
	})
}

func (s *Server) countPlay(w http.ResponseWriter, r *http.Request) error {
	if err := s.Store.CountPlay(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// qoe collects what only the player can see: how long listeners waited.
func (s *Server) qoe(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		StartupMS int64 `json:"startup_ms"`
		Rebuffers int64 `json:"rebuffers"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.StartupMS < 0 || in.StartupMS > 120_000 || in.Rebuffers < 0 || in.Rebuffers > 1000 {
		return bad("out_of_range", "Those playback numbers are not plausible.")
	}
	if in.StartupMS > 0 {
		s.starts.Add(1)
		s.startMillis.Add(in.StartupMS)
	}
	s.rebuffers.Add(in.Rebuffers)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) error {
	c, err := s.Store.Comments(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"comments": c})
}

func (s *Server) addComment(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Author string `json:"author"`
		Body   string `json:"body"`
		AtMS   int64  `json:"at_ms"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	t, err := s.Store.Track(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	author, err := text("name", in.Author, 40)
	if err != nil {
		return err
	}
	body, err := text("comment", in.Body, 280)
	if err != nil {
		return err
	}
	if in.AtMS < 0 || in.AtMS > t.DurationMS {
		return bad("invalid_time", "That moment is outside the track.")
	}
	c, err := s.Store.AddComment(r.Context(), t.ID, store.Comment{Author: author, Body: body, AtMS: in.AtMS})
	if err != nil {
		return err
	}
	return reply(w, http.StatusCreated, c)
}

var mediaTypes = map[string]string{
	".m3u8": "application/vnd.apple.mpegurl",
	".m4s":  "audio/mp4",
	".mp4":  "audio/mp4",
}

// media needs no database, only the signing key, so in production a CDN edge
// can do this job and this handler becomes the origin.
func (s *Server) media(w http.ResponseWriter, r *http.Request) {
	s.mediaRequests.Add(1)
	track, version, file := r.PathValue("track"), r.PathValue("version"), r.PathValue("file")
	if err := s.Signer.Verify(r.PathValue("exp"), r.PathValue("sig"), track, version); err != nil {
		s.mediaDenied.Add(1)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	ctype, ok := mediaTypes[path.Ext(file)]
	if !ok || !fs.ValidPath(file) {
		http.NotFound(w, r)
		return
	}
	obj, err := s.Blobs.Open(r.Context(), "hls/"+track+"/"+version+"/"+file)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.Log.Error("open media", "err", err)
			http.Error(w, "storage unavailable", http.StatusBadGateway)
			return
		}
		http.NotFound(w, r)
		return
	}
	defer obj.Close()
	w.Header().Set("Content-Type", ctype)
	// Versioned paths never change content. "private" because the URL is a
	// credential; a CDN would verify the token, strip it and cache by the rest.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(&meter{ResponseWriter: w, s: s, ctx: r.Context()}, r, "", obj.ModTime(), obj)
}

// meter counts bytes served and applies the optional demo throttle.
type meter struct {
	http.ResponseWriter
	s   *Server
	ctx context.Context
}

func (m *meter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		chunk := p
		if kbps := m.s.ThrottleKbps; kbps > 0 {
			chunk = p[:min(len(p), max(1, kbps*1000/8/20))] // 50ms worth
			select {
			case <-m.ctx.Done():
				return total, m.ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		n, err := m.ResponseWriter.Write(chunk)
		total += n
		m.s.mediaBytes.Add(int64(n))
		if err != nil {
			return total, err
		}
		if m.s.ThrottleKbps > 0 {
			http.NewResponseController(m.ResponseWriter).Flush()
		}
		p = p[n:]
	}
	return total, nil
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Ping(r.Context()); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	io.WriteString(w, "ok\n")
}

// metrics writes the Prometheus text format.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	depth, err := s.Store.QueueDepth(r.Context())
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for _, m := range []struct {
		name, kind string
		v          float64
	}{
		{"undertow_transcode_queue_depth", "gauge", float64(depth)},
		{"undertow_transcode_succeeded_total", "counter", float64(s.Pool.Succeeded.Load())},
		{"undertow_transcode_failed_total", "counter", float64(s.Pool.Failed.Load())},
		{"undertow_transcode_retried_total", "counter", float64(s.Pool.Retried.Load())},
		{"undertow_transcode_busy_seconds_total", "counter", float64(s.Pool.BusyMillis.Load()) / 1000},
		{"undertow_media_requests_total", "counter", float64(s.mediaRequests.Load())},
		{"undertow_media_denied_total", "counter", float64(s.mediaDenied.Load())},
		{"undertow_media_bytes_total", "counter", float64(s.mediaBytes.Load())},
		{"undertow_playback_startup_seconds_sum", "counter", float64(s.startMillis.Load()) / 1000},
		{"undertow_playback_startup_seconds_count", "counter", float64(s.starts.Load())},
		{"undertow_playback_rebuffers_total", "counter", float64(s.rebuffers.Load())},
	} {
		fmt.Fprintf(w, "# TYPE %s %s\n%s %g\n", m.name, m.kind, m.name, m.v)
	}
}
