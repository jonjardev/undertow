// Package media turns an untrusted upload into an adaptive HLS stream.
package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	SegmentSeconds = 6
	MaxDuration    = 3 * time.Hour
	PeakCount      = 400
)

// Renditions is the bitrate ladder, lowest first.
var Renditions = []struct {
	Name    string
	Bitrate string
}{{"64k", "64k"}, {"128k", "128k"}, {"256k", "256k"}}

// ErrUnsupported means the file itself is the problem, so retrying is pointless.
var ErrUnsupported = errors.New("unsupported audio")

// inputLimits treats the upload as hostile. ffmpeg also reads playlist formats
// that reference other files and URLs, so an uploaded "song" could otherwise
// make the server fetch internal addresses or read local files.
var inputLimits = []string{
	"-protocol_whitelist", "file,pipe",
	"-format_whitelist", "wav,w64,aiff,mp3,flac,ogg,aac,mov,mp4,m4a,matroska,webm",
}

type Analysis struct {
	Duration time.Duration
	Loudness float64 // integrated loudness, LUFS (EBU R128)
	Peaks    []int   // PeakCount values, 0-100
}

func Probe(ctx context.Context, src string) (time.Duration, error) {
	args := append([]string{"-v", "error"}, inputLimits...)
	args = append(args, "-select_streams", "a:0", "-show_entries", "stream=codec_name:format=duration", "-of", "json", src)
	out, err := run(ctx, "ffprobe", args...)
	if err != nil {
		return 0, err
	}
	var p struct {
		Streams []struct {
			Codec string `json:"codec_name"`
		}
		Format struct{ Duration string }
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return 0, err
	}
	if len(p.Streams) == 0 {
		return 0, fmt.Errorf("%w: the file has no audio track", ErrUnsupported)
	}
	secs, _ := strconv.ParseFloat(p.Format.Duration, 64)
	if d := time.Duration(secs * float64(time.Second)); d > MaxDuration {
		return 0, fmt.Errorf("%w: tracks can be at most %s long", ErrUnsupported, MaxDuration)
	} else {
		return d, nil
	}
}

var integrated = regexp.MustCompile(`I:\s+(-?[\d.]+) LUFS`)

// Analyze measures loudness and waveform peaks in a single decode. It reads
// samples as a stream, so memory does not grow with track length.
func Analyze(ctx context.Context, src string) (Analysis, error) {
	const rate, hop = 8000, 80 // one peak per 10ms
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := append([]string{"-nostdin", "-hide_banner", "-nostats", "-v", "info"}, inputLimits...)
	args = append(args, "-i", src, "-map", "0:a:0", "-af", "ebur128=framelog=quiet",
		"-ac", "1", "-ar", strconv.Itoa(rate), "-f", "s16le", "pipe:1")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	log := &tail{max: 16 << 10}
	cmd.Stderr = log
	pcm, err := cmd.StdoutPipe()
	if err != nil {
		return Analysis{}, err
	}
	if err := cmd.Start(); err != nil {
		return Analysis{}, err
	}
	var fine []float64
	var samples int64
	r := bufio.NewReaderSize(pcm, 64<<10)
	buf := make([]byte, hop*2)
	for {
		n, rerr := io.ReadFull(r, buf)
		peak := 0.0
		for i := 0; i+1 < n; i += 2 {
			peak = max(peak, math.Abs(float64(int16(binary.LittleEndian.Uint16(buf[i:])))))
			samples++
		}
		if n > 1 {
			fine = append(fine, peak)
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
				cancel()
				cmd.Wait()
				return Analysis{}, rerr
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		return Analysis{}, classify(ctx, "ffmpeg", err, log.String())
	}
	if samples == 0 {
		return Analysis{}, fmt.Errorf("%w: no audio could be decoded", ErrUnsupported)
	}
	m := integrated.FindAllStringSubmatch(log.String(), -1)
	if m == nil {
		return Analysis{}, errors.New("ffmpeg reported no loudness summary")
	}
	lufs, err := strconv.ParseFloat(m[len(m)-1][1], 64)
	if err != nil {
		return Analysis{}, err
	}
	return Analysis{
		Duration: time.Duration(samples) * time.Second / rate,
		Loudness: lufs,
		Peaks:    downsample(fine, PeakCount),
	}, nil
}

// downsample reduces peaks to n bars scaled so the loudest is 100. It averages
// the squares in each bar: taking the maximum makes modern, heavily limited
// masters look like a solid block.
func downsample(in []float64, n int) []int {
	out := make([]int, n)
	if len(in) == 0 {
		return out
	}
	bars, top := make([]float64, n), 0.0
	for i := range bars {
		lo := i * len(in) / n
		hi := max(lo+1, (i+1)*len(in)/n)
		sum := 0.0
		for _, v := range in[lo:hi] {
			sum += v * v
		}
		bars[i] = math.Sqrt(sum / float64(hi-lo))
		top = max(top, bars[i])
	}
	if top > 0 {
		for i, b := range bars {
			out[i] = int(math.Round(b / top * 100))
		}
	}
	return out
}

// Transcode writes master.m3u8 plus one directory per rendition into dir.
//
// All renditions come from one ffmpeg process with one segmenter setting, so
// segment boundaries line up exactly and players can switch bitrate cleanly.
func Transcode(ctx context.Context, src, dir string) error {
	args := append([]string{"-nostdin", "-hide_banner", "-v", "error"}, inputLimits...)
	args = append(args, "-i", src, "-map_metadata", "-1")
	var streams []string
	for i, r := range Renditions {
		args = append(args, "-map", "0:a:0", fmt.Sprintf("-b:a:%d", i), r.Bitrate)
		streams = append(streams, fmt.Sprintf("a:%d,name:%s", i, r.Name))
	}
	args = append(args,
		"-c:a", "aac", "-ar", "44100", "-ac", "2",
		"-f", "hls",
		"-hls_time", strconv.Itoa(SegmentSeconds),
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4",
		"-hls_flags", "independent_segments",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(dir, "%v", "seg_%05d.m4s"),
		"-master_pl_name", "master.m3u8",
		"-var_stream_map", strings.Join(streams, " "),
		filepath.Join(dir, "%v", "index.m3u8"))
	_, err := run(ctx, "ffmpeg", args...)
	return err
}

func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	log := &tail{max: 4 << 10}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, log
	if err := cmd.Run(); err != nil {
		return nil, classify(ctx, name, err, log.String())
	}
	return out.Bytes(), nil
}

// classify separates "this file is bad" from "this machine is having trouble".
// Only the second is worth a retry.
func classify(ctx context.Context, name string, err error, log string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	detail := fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(log))
	for _, s := range []string{"Invalid data found", "not in allowed list", "not on whitelist", "matches no streams", "could not find codec"} {
		if strings.Contains(log, s) {
			return fmt.Errorf("%w: this file could not be read as audio (%w)", ErrUnsupported, detail)
		}
	}
	return detail
}

// tail keeps the last max bytes written, so a noisy ffmpeg cannot fill memory.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}
func (t *tail) String() string { return string(t.b) }

// CheckTools fails fast at startup rather than on the first upload.
func CheckTools() error {
	for _, t := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s is required (macOS: brew install ffmpeg): %w", t, err)
		}
	}
	return nil
}

// Files lists every output file relative to dir, with the master playlist last.
func Files(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if rel != "master.m3u8" {
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	return append(out, "master.m3u8"), err
}
