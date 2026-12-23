package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fsouza/fake-gcs-server/fakestorage"

	"undertow/internal/blob"
	"undertow/internal/signing"
	"undertow/internal/store"
	"undertow/internal/store/storetest"
	"undertow/internal/worker"
)

func start(t *testing.T) string {
	t.Helper()
	st := storetest.Open(t)
	blobs, err := blob.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, st, blobs)
}

func serve(t *testing.T, st *store.Store, blobs blob.Store) string {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	pool := worker.New(st, blobs, log)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { pool.Run(ctx, 2); close(stopped) }()
	s := &Server{Store: st, Blobs: blobs, Signer: signing.New([]byte("test"), time.Hour), Pool: pool, Web: fstest.MapFS{}, Log: log, MaxUpload: 8 << 20}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { srv.Close(); cancel(); <-stopped })
	return srv.URL
}

func upload(t *testing.T, base string, audio []byte, title string) (int, store.Track) {
	t.Helper()
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	m.WriteField("title", title)
	m.WriteField("artist", "tester")
	f, _ := m.CreateFormFile("file", "a.wav")
	f.Write(audio)
	m.Close()
	res, err := http.Post(base+"/api/v1/tracks", m.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var tr store.Track
	json.NewDecoder(res.Body).Decode(&tr)
	return res.StatusCode, tr
}

func settle(t *testing.T, base, id string) store.Track {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var tr store.Track
		json.Unmarshal(get(t, base+"/api/v1/tracks/"+id, 200), &tr)
		if tr.Status != store.StatusProcessing {
			return tr
		}
	}
	t.Fatal("track never left processing")
	return store.Track{}
}

func get(t *testing.T, url string, want int) []byte {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		t.Fatalf("GET %s = %d, want %d: %s", url, res.StatusCode, want, b)
	}
	return b
}

func tone(t *testing.T, seconds string) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tone.wav")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=440:duration="+seconds, "-ac", "2", p).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestUploadToPlayback(t *testing.T) {
	t.Run("local disk", func(t *testing.T) { uploadToPlayback(t, start(t)) })
	t.Run("cloud storage", func(t *testing.T) {
		gcs := fakestorage.NewServer(nil)
		t.Cleanup(gcs.Stop)
		gcs.CreateBucketWithOpts(fakestorage.CreateBucketOpts{Name: "media"})
		uploadToPlayback(t, serve(t, storetest.Open(t), blob.NewGCS(gcs.Client(), "media")))
	})
}

func uploadToPlayback(t *testing.T, base string) {
	code, tr := upload(t, base, tone(t, "20"), "Tone")
	if code != http.StatusAccepted {
		t.Fatalf("upload = %d", code)
	}
	tr = settle(t, base, tr.ID)
	if tr.Status != store.StatusReady || len(tr.Peaks) != 400 || tr.DurationMS < 19_900 || tr.DurationMS > 20_100 {
		t.Fatalf("unexpected track: status=%s peaks=%d duration=%d", tr.Status, len(tr.Peaks), tr.DurationMS)
	}

	res, err := http.Post(base+"/api/v1/tracks/"+tr.ID+"/streams", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var stream struct {
		HLSURL string `json:"hls_url"`
	}
	json.NewDecoder(res.Body).Decode(&stream)
	root := base + strings.TrimSuffix(stream.HLSURL, "master.m3u8")
	if n := strings.Count(string(get(t, root+"master.m3u8", 200)), "#EXT-X-STREAM-INF"); n != 3 {
		t.Fatalf("master lists %d renditions, want 3", n)
	}

	// Bitrate switching is only clean if every rendition cuts at the same times.
	cuts := func(name string) (out []string) {
		for _, l := range strings.Split(string(get(t, root+name+"/index.m3u8", 200)), "\n") {
			if strings.HasPrefix(l, "#EXTINF") {
				out = append(out, l)
			}
		}
		return
	}
	low := strings.Join(cuts("64k"), "")
	if low == "" || low != strings.Join(cuts("128k"), "") || low != strings.Join(cuts("256k"), "") {
		t.Fatal("segment boundaries differ between renditions")
	}

	// A real HLS client must be able to walk the signed URLs and decode every
	// rendition. "-map 0" matters: without it ffmpeg drops two of the three
	// mid-read and then flags its own first packet as corrupt.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", base+stream.HLSURL, "-map", "0", "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("ffmpeg could not play the stream: %v %s", err, out)
	}

	// Byte ranges must work: players and CDNs both ask for them.
	req, _ := http.NewRequest("GET", root+"64k/seg_00001.m4s", nil)
	whole := get(t, req.URL.String(), 200)
	req.Header.Set("Range", "bytes=100-199")
	part, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer part.Body.Close()
	if b, _ := io.ReadAll(part.Body); part.StatusCode != 206 || !bytes.Equal(b, whole[100:200]) {
		t.Fatalf("range request = %d with %d bytes", part.StatusCode, len(b))
	}

	// Tampering and escaping are refused.
	get(t, strings.Replace(root, tr.ID, store.NewID(), 1)+"master.m3u8", 403)
	get(t, root+"64k/%2e%2e%2f%2e%2e%2f%2e%2e%2f%2e%2e%2f%2e%2e%2fdb.mp4", 404)
}

func TestBadUploadsFailClearly(t *testing.T) {
	base := start(t)
	for name, data := range map[string][]byte{
		"not audio":         []byte(strings.Repeat("this is not audio ", 500)),
		"empty":             {},
		"playlist with URL": []byte("#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\n" + base + "/healthz\n#EXT-X-ENDLIST\n"),
		"concat script":     []byte("ffconcat version 1.0\nfile /etc/hosts\n"),
	} {
		t.Run(name, func(t *testing.T) {
			_, tr := upload(t, base, data, "bad")
			if got := settle(t, base, tr.ID); got.Status != store.StatusFailed || got.Error == "" {
				t.Fatalf("status=%s error=%q, want an explained failure", got.Status, got.Error)
			}
		})
	}
	if code, _ := upload(t, base, make([]byte, 9<<20), "big"); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload = %d, want 413", code)
	}
	if code, _ := upload(t, base, []byte("x"), "   "); code != http.StatusBadRequest {
		t.Fatalf("blank title = %d, want 400", code)
	}
}
