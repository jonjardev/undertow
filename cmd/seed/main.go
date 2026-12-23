// Command seed composes a few original demo tracks and uploads them through
// the public API. Synthesising them avoids shipping anyone's copyrighted music.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"os"
	"time"
)

const rate = 44100

type song struct {
	title, artist string
	bpm           float64
	root          float64   // Hz
	chords        [][]int   // semitones above root, one chord per bar
	arrange       []section // four bars each
	gain          float64   // deliberately varied, to exercise loudness matching
	seed          uint64
	comments      []comment
}
type section struct{ pad, bass, kick, hat, arp float64 }
type comment struct {
	author, body string
	at           float64
}

var minor = [][]int{{0, 3, 7, 10}, {-4, 0, 3, 7}, {-9, -5, 0, 3}, {-2, 2, 5, 9}}
var dorian = [][]int{{0, 3, 7, 14}, {5, 9, 12, 15}, {0, 3, 10, 14}, {-2, 2, 5, 12}}
var major = [][]int{{0, 4, 7, 11}, {-3, 0, 4, 7}, {5, 9, 12, 16}, {-5, -1, 2, 5}}

var songs = []song{
	{"Night Ferry", "Undertow Demo", 84, 110, minor, []section{{.8, 0, 0, 0, 0}, {.8, .6, 0, .3, .4}, {.7, 1, 1, .6, .6}, {.9, 0, 0, 0, .9}, {.7, 1, 1, .8, .7}, {.8, .3, 0, 0, .2}}, .55, 1,
		[]comment{{"demo listener", "The space before the beat arrives.", 20}, {"demo producer", "Drums out, arp up. Nice break.", 37}}},
	{"Tidal Lock", "Undertow Demo", 124, 98, dorian, []section{{0, 0, 1, .4, 0}, {.3, .9, 1, .7, 0}, {.5, 1, 1, .9, .8}, {.9, 0, 0, .3, .8}, {.5, 1, 1, 1, 1}, {.4, 1, 1, 1, .8}, {0, .5, 1, .4, 0}}, 1.5, 2,
		[]comment{{"demo listener", "Here comes the drop.", 30.5}, {"demo engineer", "This one is mastered hot. Watch the gain in stream details.", 8}}},
	{"Paper Lanterns", "Undertow Demo", 72, 130.81, major, []section{{.5, 0, 0, 0, .7}, {.8, .4, 0, 0, .9}, {.9, .7, .5, .3, .8}, {.6, .3, 0, 0, 1}, {.9, 0, 0, 0, .3}}, .3, 3,
		[]comment{{"demo listener", "Very quiet master, left exactly as it is.", 12}}},
	{"Slack Water", "Undertow Demo", 100, 87.31, minor, []section{{.4, .6, 0, .6, 0}, {.5, 1, .9, .7, .3}, {.9, .4, 0, .2, .9}, {.6, 1, 1, .9, .7}, {.8, .6, 0, 0, .2}}, .8, 4, nil},
}

func main() {
	base := flag.String("url", "http://127.0.0.1:8080", "server address")
	flag.Parse()
	for _, s := range songs {
		if err := publish(*base, s); err != nil {
			fmt.Fprintf(os.Stderr, "seed %q: %v\n", s.title, err)
			os.Exit(1)
		}
		fmt.Println("published", s.title)
	}
}

func publish(base string, s song) error {
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	m.WriteField("title", s.title)
	m.WriteField("artist", s.artist)
	f, err := m.CreateFormFile("file", "track.wav")
	if err != nil {
		return err
	}
	f.Write(wav(render(s)))
	m.Close()
	var t struct{ ID, Status, Error string }
	if err := call(http.MethodPost, base+"/api/v1/tracks", m.FormDataContentType(), &body, &t); err != nil {
		return err
	}
	for deadline := time.Now().Add(time.Minute); t.Status == "processing"; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("still processing after a minute")
		}
		if err := call(http.MethodGet, base+"/api/v1/tracks/"+t.ID, "", nil, &t); err != nil {
			return err
		}
	}
	if t.Status != "ready" {
		return fmt.Errorf("%s: %s", t.Status, t.Error)
	}
	for _, c := range s.comments {
		b, _ := json.Marshal(map[string]any{"author": c.author, "body": c.body, "at_ms": int(c.at * 1000)})
		if err := call(http.MethodPost, base+"/api/v1/tracks/"+t.ID+"/comments", "application/json", bytes.NewReader(b), nil); err != nil {
			return err
		}
	}
	return nil
}

func call(method, url, ctype string, body io.Reader, out any) error {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ctype)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, url, res.Status, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func render(s song) [][2]float64 {
	beat := 60 / s.bpm
	bar := 4 * beat
	total := float64(len(s.arrange)*4)*bar + 3
	out := make([][2]float64, int(total*rate))
	rng := rand.New(rand.NewPCG(s.seed, 7))
	hz := func(semi int) float64 { return s.root * math.Pow(2, float64(semi)/12) }

	// add mixes one note: voice(t) is its waveform, env its shape over time.
	add := func(at, dur, vol, pan float64, voice func(t float64) float64) {
		if vol == 0 {
			return
		}
		start := int(at * rate)
		for i := range int(dur * rate) {
			if start+i >= len(out) {
				return
			}
			t := float64(i) / rate
			v := voice(t) * vol
			out[start+i][0] += v * (1 - pan) / 2
			out[start+i][1] += v * (1 + pan) / 2
		}
	}
	sin := func(f, t float64) float64 { return math.Sin(2 * math.Pi * f * t) }

	for si, sec := range s.arrange {
		for b := range 4 {
			at := float64(si*4+b) * bar
			chord := s.chords[b%len(s.chords)]
			for i, n := range chord {
				f := hz(n + 12)
				add(at, bar*1.25, sec.pad*.16, float64(i)/3*1.2-.6, func(t float64) float64 {
					env := math.Min(1, t/(bar*.3)) * math.Min(1, (bar*1.25-t)/(bar*.3))
					bright := .3 + .15*sin(.15, at+t)
					return env * (sin(f*.997, t) + sin(f*1.003, t) + bright*sin(2*f, t) + bright*.5*sin(3*f, t)) / 2
				})
			}
			for i := range 8 {
				t0 := at + float64(i)*beat/2
				if i%2 == 0 && (s.bpm > 110 || i%4 == 0) {
					add(t0, .35, sec.kick*.75, 0, func(t float64) float64 {
						return math.Exp(-t*9) * math.Sin(2*math.Pi*(48*t+9*(1-math.Exp(-t*32))))
					})
				}
				if i%2 == 1 || rng.Float64() < .4 {
					last := 0.0
					add(t0, .07, sec.hat*(.1+.06*rng.Float64()), .3, func(t float64) float64 {
						n := rng.Float64()*2 - 1
						d := n - last // crude high-pass
						last = n
						return d * math.Exp(-t*70)
					})
				}
				if i != 0 && i != 4 || s.bpm < 110 && i%4 == 0 {
					f := hz(chord[0] - 12)
					if chord[0] < -4 {
						f *= 2
					}
					add(t0, beat*.48, sec.bass*.42, 0, func(t float64) float64 {
						env := math.Min(1, t/.008) * math.Exp(-t*2.5) * math.Min(1, (beat*.48-t)/.02)
						return env * math.Tanh(1.6*(sin(f, t)+.35*sin(2*f, t)))
					})
				}
			}
			for i := range 16 {
				if rng.Float64() > .72 {
					continue
				}
				f := hz(chord[(i*3+b)%len(chord)] + 24 + 12*(i/8%2))
				t0, pan := at+float64(i)*beat/4, .8*math.Sin(float64(i))
				for echo := range 3 {
					add(t0+float64(echo)*beat*.75, .5, sec.arp*.15*math.Pow(.42, float64(echo)), pan*math.Pow(-1, float64(echo)), func(t float64) float64 {
						return math.Min(1, t/.004) * math.Exp(-t*8) * (sin(f, t) + .3*sin(2*f, t)*math.Exp(-t*12))
					})
				}
			}
		}
	}
	for i := range out {
		fade := math.Min(1, float64(len(out)-i)/(3*rate))
		for c := range 2 {
			out[i][c] = math.Tanh(out[i][c]*s.gain*1.5) * .95 * fade
		}
	}
	return out
}

func wav(s [][2]float64) []byte {
	n := len(s) * 4
	b := make([]byte, 0, 44+n)
	le := binary.LittleEndian
	b = append(b, "RIFF"...)
	b = le.AppendUint32(b, uint32(36+n))
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, 2)
	b = le.AppendUint32(b, rate)
	b = le.AppendUint32(b, rate*4)
	b = le.AppendUint16(b, 4)
	b = le.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(n))
	for _, f := range s {
		for _, v := range f {
			b = le.AppendUint16(b, uint16(int16(v*32767)))
		}
	}
	return b
}
