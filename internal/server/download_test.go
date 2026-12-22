package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yingshi/internal/apppaths"
	"yingshi/internal/playback"
)

func downloadFixture(t *testing.T, handler http.HandlerFunc) (*App, func(string) string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	app := downloadTestServer(t, filepath.Join(dir, "download-jobs"))
	return app, func(path string) string {
		route, err := app.mediaAddress(upstream.URL+path, map[string]string{"Referer": "https://example.org/"}, "", "", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return route
	}
}

func downloadTestServer(t *testing.T, store string) *App {
	t.Helper()
	app := New(playback.NewRegistry(0), nil, nil)
	local := httptest.NewServer(app.MainHandler())
	app.Registry.SetPort(local.Listener.Addr().(*net.TCPAddr).Port)
	t.Cleanup(local.Close)
	t.Cleanup(app.CloseDownloads)
	if err := app.RestoreDownloads(store); err != nil {
		t.Fatal(err)
	}
	return app
}

func waitDownloadProgress(t *testing.T, app *App, id string, minDone int64) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		current := app.downloadStatus(id)
		if current["state"] != "running" {
			t.Fatalf("download stopped early: %v", current)
		}
		if current["done"].(int64) >= minDone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("download did not reach checkpoint")
}

func TestPauseAndResumeDownload(t *testing.T) {
	data := makeDownloadSample(150000)
	const prefix = 64 * 1024
	var requests atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"pause-test"`)
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:prefix])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", prefix) {
			t.Errorf("unexpected resume range %s", r.Header.Get("Range"))
		}
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(data))
	})
	task, err := app.startDownload(route("/video.mp4"), "pause", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	id := task["id"].(string)
	waitDownloadProgress(t, app, id, prefix)
	if err := app.pauseDownload(id); err != nil {
		t.Fatal(err)
	}
	state := awaitJob(t, app, task, "paused")
	if state["done"] != int64(prefix) || state["resumable"] != true || state["pausing"] != false {
		t.Fatalf("lost progress: %v", state)
	}
	resumed, err := app.resumeDownload(id)
	if err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, awaitJob(t, app, resumed, "done"), data)
}

func TestDownloadContinuesAfterClosingApplication(t *testing.T) {
	data := makeDownloadSample(150000)
	const prefix = 70 * 1024
	var requests atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"same-version"`)
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:prefix])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", prefix) || r.Header.Get("If-Range") != `"same-version"` {
			t.Errorf("resume headers: %v", r.Header)
		}
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(data))
	})
	entry := app.Registry.Get(lastSegment(route("/video.mp4")))
	media, err := app.Registry.Register(entry.URL, map[string]string{"Authorization": "Bearer fixture"}, "", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	job, err := app.startDownload(media, "resume after exit", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	id := job["id"].(string)
	waitDownloadProgress(t, app, id, prefix)
	app.CloseDownloads()

	record := filepath.Join(app.downloadStore, id+".json")
	if info, err := os.Stat(record); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("private download record missing: %v %v", info, err)
	}
	reopened := downloadTestServer(t, app.downloadStore)
	state := reopened.downloadStatus(id)
	if state["state"] != "paused" || state["done"] != int64(prefix) || state["media"] == media || state["resumable"] != true {
		t.Fatalf("restored task: %v", state)
	}
	retry, err := reopened.resumeDownload(id)
	if err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, awaitJob(t, reopened, retry, "done"), data)
	if _, err := os.Stat(record); !os.IsNotExist(err) || requests.Load() != 2 {
		t.Fatalf("finished record retained or wrong request count: %v %d", err, requests.Load())
	}
}

func awaitJob(t *testing.T, app *App, job map[string]any, expected string) map[string]any {
	t.Helper()
	if job["state"] != "running" {
		t.Fatalf("missing start state: %v", job)
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		current := app.downloadStatus(job["id"].(string))
		if current["state"] == expected {
			return current
		}
		if current["state"] != "running" {
			t.Fatalf("unexpected task %v", current)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("task timed out")
	return nil
}
func TestDownloadDirectAndHLS(t *testing.T) {
	data := []byte("\x00\x00\x00\x18ftypisom12345678")
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://example.org/" {
			http.Error(w, "missing header", 403)
			return
		}
		switch r.URL.Path {
		case "/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=500\nhigh.m3u8\n")
		case "/high.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MAP:URI=\"clip.mp4\",BYTERANGE=\"12@0\"\n#EXTINF:1,\n#EXT-X-BYTERANGE:4@12\nclip.mp4\n#EXTINF:1,\n#EXT-X-BYTERANGE:4\nclip.mp4\n#EXT-X-ENDLIST\n")
		case "/clip.mp4":
			http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(data))
		default:
			http.NotFound(w, r)
		}
	})
	if _, err := app.startDownload("/api/config", "bad", downloadOrigin{}); err == nil {
		t.Fatal("non-media route accepted")
	}
	direct, err := app.startDownload(route("/clip.mp4"), "same/name", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	hls, err := app.startDownload(route("/master.m3u8"), "same/name", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	var previous string
	for _, job := range []map[string]any{direct, hls} {
		result := awaitJob(t, app, job, "done")
		path := result["path"].(string)
		if path == previous || filepath.Dir(path) != app.downloadDirectory() || filepath.Ext(path) != ".mp4" {
			t.Fatal(path)
		}
		previous = path
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, got) {
			t.Fatalf("corrupt output %x %v", got, err)
		}
		if result["done"] != result["total"] {
			t.Fatal(result)
		}
	}
	if len(app.downloadStatus("")["items"].([]map[string]any)) != 2 {
		t.Fatal("jobs lost")
	}
	if err := os.Remove(previous); err != nil {
		t.Fatal(err)
	}
	items := app.downloadStatus("")["items"].([]map[string]any)
	if len(items) != 1 || items[0]["id"] != direct["id"] {
		t.Fatalf("deleted video still listed or other job removed: %v", items)
	}
	if err := app.deleteDownloadRecord(direct["id"].(string)); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(items[0]["path"].(string)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("deleting the record changed the video: %v", err)
	}
	if len(app.downloadStatus("")["items"].([]map[string]any)) != 0 {
		t.Fatal("completed record still listed")
	}
}

func TestDownloadRemovesMissingAndDiscardedPartials(t *testing.T) {
	app, route := downloadFixture(t, http.NotFound)
	media := route("/sample.mp4")
	makePartial := func() *downloadJob {
		job := &downloadJob{id: downloadID(), title: "sample", media: media, state: "paused",
			upstream: savedDownloadMedia(media, app.Registry.Get(lastSegment(media))), done: 1}
		job.checkpoint.path = app.downloadPartPath(job)
		job.checkpoint.size = 1
		job.checkpoint.stagingDir = app.downloadStagePath(job)
		if err := os.MkdirAll(job.checkpoint.stagingDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(job.checkpoint.path, []byte{1}, 0600); err != nil {
			t.Fatal(err)
		}
		if err := app.saveDownload(job); err != nil {
			t.Fatal(err)
		}
		app.downloads[job.id] = job
		return job
	}
	missing, discarded, kept := makePartial(), makePartial(), makePartial()
	if err := os.Remove(missing.checkpoint.path); err != nil {
		t.Fatal(err)
	}
	reopened := downloadTestServer(t, app.downloadStore)
	if len(reopened.downloads) != 2 || reopened.downloads[missing.id] != nil {
		t.Fatal("restored a missing partial or dropped a valid one")
	}
	for range 2 {
		if result := reopened.cancelDownload(discarded.id); result["ok"] != true {
			t.Fatalf("discard failed: %v", result)
		}
	}
	items := reopened.downloadStatus("")["items"].([]map[string]any)
	if len(items) != 1 || items[0]["id"] != kept.id {
		t.Fatalf("unexpected remaining jobs: %v", items)
	}
	for _, job := range []*downloadJob{missing, discarded} {
		for _, path := range []string{job.checkpoint.path, job.checkpoint.stagingDir, filepath.Join(app.downloadStore, job.id+".json")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("leftover download file %s: %v", path, err)
			}
		}
	}
	if err := os.Remove(kept.checkpoint.path); err != nil {
		t.Fatal(err)
	}
	if len(reopened.downloadStatus("")["items"].([]map[string]any)) != 0 {
		t.Fatal("missing partial still listed")
	}
	recordOnly := makePartial()
	for range 2 {
		if err := app.deleteDownloadRecord(recordOnly.id); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(recordOnly.checkpoint.path); err != nil || !bytes.Equal(got, []byte{1}) {
		t.Fatalf("deleting a paused record changed its partial file: %v", err)
	}
	if again := downloadTestServer(t, app.downloadStore); len(again.downloads) != 0 {
		t.Fatal("removed downloads returned after restart")
	}
}

func TestDownloadCancellation(t *testing.T) {
	started := make(chan struct{})
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte{0x47}, 8192))
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			t.Error("upstream request not canceled")
		}
	})
	media := route("/slow.ts")
	first, err := app.startDownload(media, "one", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("not started")
	}
	repeat, err := app.startDownload(media, "two", downloadOrigin{})
	if err != nil || repeat["id"] != first["id"] {
		t.Fatal("duplicate job")
	}
	if err := app.deleteDownloadRecord(first["id"].(string)); err == nil {
		t.Fatal("removed a running download")
	}
	app.cancelDownload(first["id"].(string))
	awaitJob(t, app, first, "canceled")
	files, _ := os.ReadDir(app.downloadDirectory())
	if len(files) != 0 {
		t.Fatal("partial file left behind")
	}
}

func TestDirectDownloadResumesAfterDisconnectAnd502(t *testing.T) {
	data := append([]byte("\x00\x00\x00\x18ftypisom"), bytes.Repeat([]byte("sample bytes"), 10000)...)
	const offset = 64 * 1024
	var requests atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"same-video"`)
		switch requests.Add(1) {
		case 1:
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:offset])
			return
		case 2, 3:
			if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", offset) || r.Header.Get("If-Range") != `"same-video"` {
				t.Errorf("unexpected resume headers: %v", r.Header)
			}
			if requests.Load() == 2 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(data))
		default:
			t.Error("unexpected extra request")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	job, err := app.startDownload(route("/video.mp4"), "resumed", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	result := awaitJob(t, app, job, "done")
	assertDownloaded(t, result, data)
	if requests.Load() != 3 {
		t.Fatalf("got %d requests, want 3", requests.Load())
	}
}

func TestDirectDownloadVerifiesSavedBytesAfterAddressChange(t *testing.T) {
	data := makeDownloadSample(160000)
	const prefix = 72000
	different := bytes.Clone(data)
	different[prefix-1] ^= 1
	allowRemainder := make(chan struct{})
	var oldRequests, changedRequests, freshRequests atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.mp4":
			if oldRequests.Add(1) == 1 {
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.Write(data[:prefix])
				return
			}
			w.WriteHeader(http.StatusForbidden)
		case "/changed.mp4", "/fresh.mp4":
			if r.Header.Get("Range") != "" {
				t.Error("verification must read from the start of the replacement")
			}
			if r.URL.Path == "/changed.mp4" {
				changedRequests.Add(1)
				http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(different))
				return
			}
			freshRequests.Add(1)
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:64<<10])
			w.(http.Flusher).Flush()
			select {
			case <-allowRemainder:
				w.Write(data[64<<10:])
			case <-r.Context().Done():
			}
		}
	})
	origin := downloadOrigin{Source: "fixture", Episode: "same-episode"}
	job, err := app.startDownload(route("/old.mp4"), "renewed address", origin)
	if err != nil {
		t.Fatal(err)
	}
	id := job["id"].(string)
	if result := awaitJob(t, app, job, "error"); result["done"] != int64(prefix) {
		t.Fatalf("download checkpoint = %v", result)
	}
	changed, err := app.startDownload(route("/changed.mp4"), "renewed address", origin)
	if err != nil || changed["id"] != id {
		t.Fatalf("replacement lost the existing task: %v %v", changed, err)
	}
	checkMismatch := func(app *App, state map[string]any) {
		t.Helper()
		result := awaitJob(t, app, state, "error")
		if result["done"] != int64(prefix) || result["message"] != errDownloadPrefixChanged.Error() {
			t.Fatalf("replacement should preserve progress on mismatch: %v", result)
		}
		file := app.downloadPartPath(&downloadJob{id: id, title: "renewed address"})
		if saved, err := os.ReadFile(file); err != nil || !bytes.Equal(saved, data[:prefix]) {
			t.Fatalf("checkpoint file changed: size=%d, error=%v", len(saved), err)
		}
	}
	checkMismatch(app, changed)
	freshURL := app.Registry.Get(lastSegment(route("/fresh.mp4"))).URL
	app.CloseDownloads()

	reopened := downloadTestServer(t, app.downloadStore)
	resumed, err := reopened.resumeDownload(id)
	if err != nil {
		t.Fatal(err)
	}
	checkMismatch(reopened, resumed)

	freshRoute, err := reopened.Registry.Register(freshURL, nil, "", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	resumed, err = reopened.startDownload(freshRoute, "renewed address", origin)
	if err != nil || resumed["id"] != id {
		t.Fatalf("download did not resume the same task: %v %v", resumed, err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		state := reopened.downloadStatus(id)
		if state["verified"] == int64(64<<10) {
			if state["retrying"] != false || state["verify_total"] != int64(prefix) || state["done"] != int64(prefix) {
				t.Fatalf("incorrect verification progress: %v", state)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no verification progress: %v", state)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(allowRemainder)
	finished := awaitJob(t, reopened, resumed, "done")
	if finished["verify_total"] != int64(0) {
		t.Fatalf("verification still active: %v", finished)
	}
	assertDownloaded(t, finished, data)
	if changedRequests.Load() != 2 || freshRequests.Load() != 1 {
		t.Fatalf("unexpected verification requests: changed=%d fresh=%d", changedRequests.Load(), freshRequests.Load())
	}
}

func TestDirectDownloadRestartsWhenRangeIsIgnored(t *testing.T) {
	data := append([]byte("\x00\x00\x00\x18ftypisom"), bytes.Repeat([]byte("replacement"), 10000)...)
	var requests atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if requests.Add(1) == 1 {
			w.Write(data[:7000])
			return
		}
		if r.Header.Get("Range") != "bytes=7000-" {
			t.Errorf("range = %q", r.Header.Get("Range"))
		}
		w.Write(data)
	})
	job, err := app.startDownload(route("/video.mp4"), "range ignored", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, awaitJob(t, app, job, "done"), data)
}

func TestParallelRangesResumeOnlyMissingBytes(t *testing.T) {
	const workers = 5
	data := makeDownloadSample(workers * downloadRangeSize)
	const prefix = 64 << 10
	oldRoot := apppaths.DataRoot
	apppaths.DataRoot = t.TempDir()
	t.Cleanup(func() { apppaths.DataRoot = oldRoot })
	var active, peak, initial, broken, resumed, other atomic.Int32
	var recovered atomic.Bool
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"video-v1"`)
		value := r.Header.Get("Range")
		if value == "" {
			initial.Add(1)
			http.ServeContent(w, r, "large.mp4", time.Time{}, bytes.NewReader(data))
			return
		}
		noteDownloadConcurrency(&active, &peak)
		defer active.Add(-1)
		time.Sleep(75 * time.Millisecond)
		if r.Header.Get("If-Range") != `"video-v1"` {
			t.Error("version validator missing")
		}
		switch value {
		case fmt.Sprintf("bytes=0-%d", downloadRangeSize-1):
			broken.Add(1)
			w.Header().Set("Content-Length", fmt.Sprint(downloadRangeSize))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", downloadRangeSize-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[:prefix])
			return
		case fmt.Sprintf("bytes=%d-%d", prefix, downloadRangeSize-1):
			resumed.Add(1)
			if !recovered.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		default:
			other.Add(1)
		}
		http.ServeContent(w, r, "large.mp4", time.Time{}, bytes.NewReader(data))
	})
	if app.downloadSettings()["workers"] != defaultDownloadWorkers {
		t.Fatal("missing default download concurrency")
	}
	if err := app.saveDownloadSettings(workers); err != nil {
		t.Fatal(err)
	}
	if err := app.saveDownloadSettings(maxDownloadWorkers + 1); err == nil {
		t.Fatal("accepted out-of-range download concurrency")
	}
	address := route("/large.mp4")
	job, err := app.startDownload(address, "parallel", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	failed := awaitJob(t, app, job, "error")
	if failed["resumable"] != true || failed["done"] != int64(len(data)-downloadRangeSize+prefix) {
		t.Fatalf("range checkpoint missing: %v", failed)
	}
	if peak.Load() != workers {
		t.Fatalf("peak range concurrency = %d", peak.Load())
	}
	app.CloseDownloads()
	reopened := downloadTestServer(t, app.downloadStore)
	if reopened.downloadSettings()["workers"] != workers {
		t.Fatal("download concurrency was not restored")
	}
	recovered.Store(true)
	retry, err := reopened.resumeDownload(job["id"].(string))
	if err != nil || retry["id"] != job["id"] {
		t.Fatalf("retry lost task: %v %v", retry, err)
	}
	assertDownloaded(t, awaitJob(t, reopened, retry, "done"), data)
	if initial.Load() != 1 || broken.Load() != 1 || resumed.Load() != 4 || other.Load() != workers-1 {
		t.Fatalf("unexpected request counts: metadata=%d prefix=%d resume=%d other=%d",
			initial.Load(), broken.Load(), resumed.Load(), other.Load())
	}
}

func TestParallelDownloadFallsBackWhenRangesAreIgnored(t *testing.T) {
	data := makeDownloadSample(minParallelDownload)
	var full, ranged atomic.Int32
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"video"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Header.Get("Range") == "" {
			full.Add(1)
		} else {
			ranged.Add(1)
		}
		w.Write(data)
	})
	job, err := app.startDownload(route("/large.mp4"), "single fallback", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, awaitJob(t, app, job, "done"), data)
	if full.Load() != 2 || ranged.Load() == 0 {
		t.Fatalf("fallback full=%d ranged=%d", full.Load(), ranged.Load())
	}
}

func noteDownloadConcurrency(active, peak *atomic.Int32) {
	current := active.Add(1)
	for previous := peak.Load(); current > previous; previous = peak.Load() {
		if peak.CompareAndSwap(previous, current) {
			return
		}
	}
}

func makeDownloadSample(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i%239 + i/997)
	}
	copy(data, "\x00\x00\x00\x18ftypisom")
	return data
}

func TestEncryptedHLSContinuesFromFailedSegment(t *testing.T) {
	first := bytes.Repeat([]byte{0x47}, 32752)
	second := bytes.Repeat([]byte{0x53}, 50001)
	last := bytes.Repeat([]byte{0x47}, 512)
	firstKey, secondKey := []byte("fixture AES key1"), []byte("fixture AES key2")
	firstBody, secondBody := hlsTestCiphertext(t, first, firstKey, 42), hlsTestCiphertext(t, second, secondKey, 2)
	var firstRequests, secondRequests, lastRequests, active, peak atomic.Int32
	var recovered atomic.Bool
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:42\n#EXT-X-KEY:METHOD=AES-128,URI=\"first.key\"\n#EXTINF:1,\nfirst.ts\n"+
				"#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"identity\",URI=\"second.key\",IV=0x2\n#EXTINF:1,\nsecond.ts\n"+
				"#EXT-X-KEY:METHOD=NONE\n#EXTINF:1,\nplain.ts\n#EXT-X-ENDLIST\n")
		case "/first.key", "/second.key":
			if r.Header.Get("Referer") != "https://example.org/" {
				w.WriteHeader(http.StatusForbidden)
			} else if r.URL.Path == "/first.key" {
				w.Write(firstKey)
			} else {
				w.Write(secondKey)
			}
		case "/first.ts":
			firstRequests.Add(1)
			noteDownloadConcurrency(&active, &peak)
			defer active.Add(-1)
			time.Sleep(125 * time.Millisecond)
			w.Write(firstBody)
		case "/second.ts":
			attempt := secondRequests.Add(1)
			switch {
			case attempt == 1:
				w.Header().Set("Content-Length", fmt.Sprint(len(secondBody)))
				w.Write(secondBody[:37000])
			case !recovered.Load():
				w.WriteHeader(http.StatusBadGateway)
			default:
				w.Write(secondBody)
			}
		case "/plain.ts":
			lastRequests.Add(1)
			noteDownloadConcurrency(&active, &peak)
			defer active.Add(-1)
			time.Sleep(40 * time.Millisecond)
			w.Write(last)
		default:
			http.NotFound(w, r)
		}
	})
	address := route("/video.m3u8")
	job, err := app.startDownload(address, "resumed HLS", downloadOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	failed := awaitJob(t, app, job, "error")
	if failed["resumable"] != true || failed["done"] != int64(2) || !strings.Contains(failed["message"].(string), "502") {
		t.Fatalf("checkpoint missing: %v", failed)
	}
	parts, err := filepath.Glob(filepath.Join(app.downloadDirectory(), "*.part"))
	if err != nil || len(parts) != 1 {
		t.Fatalf("missing part: %v, %v", parts, err)
	}
	if saved, err := os.ReadFile(parts[0]); err != nil || !bytes.Equal(saved, first) {
		t.Fatalf("partial segment not rolled back: len %d, %v", len(saved), err)
	}
	app.CloseDownloads()
	reopened := downloadTestServer(t, app.downloadStore)
	recovered.Store(true)
	resumed, err := reopened.resumeDownload(job["id"].(string))
	if err != nil || resumed["id"] != job["id"] || resumed["done"] != int64(2) {
		t.Fatalf("retry reset the task: %v, %v", resumed, err)
	}
	assertDownloaded(t, awaitJob(t, reopened, resumed, "done"), bytes.Join([][]byte{first, second, last}, nil))
	if firstRequests.Load() != 1 || secondRequests.Load() != 5 || lastRequests.Load() != 1 || peak.Load() < 2 {
		t.Fatalf("segment requests: first=%d second=%d last=%d peak=%d",
			firstRequests.Load(), secondRequests.Load(), lastRequests.Load(), peak.Load())
	}
}

func hlsTestCiphertext(t *testing.T, plaintext, key []byte, ivLastByte byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	var iv [aes.BlockSize]byte
	iv[len(iv)-1] = ivLastByte
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	data := append(bytes.Clone(plaintext), bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(data, data)
	return data
}

func assertDownloaded(t *testing.T, result map[string]any, want []byte) {
	t.Helper()
	data, err := os.ReadFile(result["path"].(string))
	if err != nil || !bytes.Equal(data, want) || result["done"] != result["total"] {
		t.Fatalf("incomplete download: got %d bytes, want %d, %v, %v", len(data), len(want), err, result)
	}
}

func TestDownloadRejectsUnsupportedMedia(t *testing.T) {
	bodies := map[string]string{
		"/live":      "#EXTM3U\n#EXTINF:5,\nx.ts\n",
		"/encrypted": "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:5,\nx.ts\n#EXT-X-ENDLIST\n",
		"/drm":       "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,KEYFORMAT=\"com.apple.streamingkeydelivery\",URI=\"key\"\n#EXTINF:5,\nx.ts\n#EXT-X-ENDLIST\n",
		"/error":     "<html>unavailable</html>",
		"/broken":    "#EXTM3U\n#EXTINF:5,\nmissing.ts\n#EXT-X-ENDLIST\n",
		"/dash":      "<MPD></MPD>",
	}
	app, route := downloadFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if data, ok := bodies[r.URL.Path]; ok {
			fmt.Fprint(w, data)
		} else {
			http.NotFound(w, r)
		}
	})
	for path := range bodies {
		task, err := app.startDownload(route(path), "invalid", downloadOrigin{})
		if err != nil {
			t.Fatal(err)
		}
		got := awaitJob(t, app, task, "error")
		if strings.TrimSpace(got["message"].(string)) == "" || got["path"] != "" {
			t.Fatal(got)
		}
	}
	files, _ := os.ReadDir(app.downloadDirectory())
	if len(files) != 0 {
		t.Fatal("unexpected outputs")
	}
}
