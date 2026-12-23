// Package signing issues and verifies time-limited media URLs.
//
// The token lives in the URL *path*, not the query string:
//
//	/media/{exp}/{sig}/{track}/{version}/master.m3u8
//
// HLS playlists refer to their children with relative URLs, and relative URLs
// inherit the path but drop the query. One signature therefore covers the
// playlist and every segment, and playlists never need rewriting per listener.
package signing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"time"
)

var (
	ErrExpired = errors.New("signature expired")
	ErrInvalid = errors.New("signature invalid")
)

type Signer struct {
	key []byte
	ttl time.Duration
	now func() time.Time
}

func New(key []byte, ttl time.Duration) *Signer {
	return &Signer{key: key, ttl: ttl, now: time.Now}
}

// Prefix returns a signed path prefix granting access to one version of one track.
//
// Expiry is rounded to a window boundary, so a listener who replays a track
// gets the same URL and hits their browser cache. Links live between one and
// two TTLs.
func (s *Signer) Prefix(track, version string) (path string, expires time.Time) {
	expires = s.now().Truncate(s.ttl).Add(2 * s.ttl)
	exp := strconv.FormatInt(expires.Unix(), 10)
	return fmt.Sprintf("/media/%s/%s/%s/%s", exp, s.sign(exp, track, version), track, version), expires
}

func (s *Signer) Verify(exp, sig, track, version string) error {
	// Check the MAC before trusting any part of the input, expiry included.
	if !hmac.Equal([]byte(sig), []byte(s.sign(exp, track, version))) {
		return ErrInvalid
	}
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return ErrInvalid
	}
	if s.now().Unix() >= unix {
		return ErrExpired
	}
	return nil
}

func (s *Signer) sign(exp, track, version string) string {
	m := hmac.New(sha256.New, s.key)
	// "/" cannot occur inside a path element, so fields cannot run together.
	fmt.Fprintf(m, "%s/%s/%s", exp, track, version)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
