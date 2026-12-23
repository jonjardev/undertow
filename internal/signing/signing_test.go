package signing

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSigner(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := New([]byte("k"), time.Hour)
	s.now = func() time.Time { return now }
	path, _ := s.Prefix("trackA", "v1")
	p := strings.Split(path, "/") // "", media, exp, sig, track, version
	exp, sig := p[2], p[3]

	cases := []struct {
		name                     string
		exp, sig, track, version string
		advance                  time.Duration
		want                     error
	}{
		{"valid", exp, sig, "trackA", "v1", 0, nil},
		{"still valid after one ttl", exp, sig, "trackA", "v1", time.Hour - time.Second, nil},
		{"expired", exp, sig, "trackA", "v1", 2 * time.Hour, ErrExpired},
		{"other track", exp, sig, "trackB", "v1", 0, ErrInvalid},
		{"other version", exp, sig, "trackA", "v2", 0, ErrInvalid},
		{"extended expiry", "9999999999", sig, "trackA", "v1", 0, ErrInvalid},
		{"empty signature", exp, "", "trackA", "v1", 0, ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s.now = func() time.Time { return now.Add(c.advance) }
			if err := s.Verify(c.exp, c.sig, c.track, c.version); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestPrefixIsStableWithinWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).Truncate(time.Hour)
	s := New([]byte("k"), time.Hour)
	s.now = func() time.Time { return now }
	a, _ := s.Prefix("t", "v")
	now = now.Add(59 * time.Minute)
	b, _ := s.Prefix("t", "v")
	if a != b {
		t.Fatalf("URL changed inside one window, which defeats the browser cache:\n%s\n%s", a, b)
	}
}
