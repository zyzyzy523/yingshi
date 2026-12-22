package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"yingshi/internal/native"
	"yingshi/internal/playback"
)

func TestVODWatch(t *testing.T) {
	app := New(playback.NewRegistry(0), nil, nil)
	hub := native.NewHub()
	app.Native = native.NewController(nil, hub)
	events, unsubscribe := hub.Subscribe()
	defer unsubscribe()

	entry := &playback.Entry{URL: "https://example.org/main.m3u8", Origin: "https://example.org"}
	rewrite := func(playlist string, watch int) string {
		rec := httptest.NewRecorder()
		app.writeHLS(rec, entry, []byte("#EXTM3U\n"+playlist), entry.URL, nil, watch)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Body.String())
		}
		return rec.Body.String()
	}
	master := rewrite("#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"sub.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=900000\nmovie.m3u8\n", 37)
	if strings.Count(master, "?hlsWatch=37") != 1 || strings.Contains(master, "vodPart") {
		t.Fatal(master)
	}
	const live = "#EXTINF:4,\npart.ts?item=2\n"
	const vod = live + "#EXT-X-ENDLIST\n"
	if strings.Contains(rewrite(live, 37), "vodPart") || strings.Contains(rewrite(vod, 0), "vodPart") {
		t.Fatal("live or unmonitored request marked as VOD playback")
	}
	part := strings.Split(rewrite(vod, 37), "\n")[2]
	req := httptest.NewRequest(http.MethodGet, part, nil)
	upstream := app.Registry.Get(strings.TrimPrefix(req.URL.Path, "/media/"))
	if upstream == nil || upstream.URL != "https://example.org/part.ts?item=2" {
		t.Fatal("watch parameter changed upstream URL")
	}
	var count atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.URL.RawQuery != "" {
			t.Error("local watch parameter reached upstream")
		}
		if r.URL.Path == "/once" && count.Load() > 1 {
			w.WriteHeader(206)
			return
		}
		w.WriteHeader(404)
	}))
	defer up.Close()
	for _, tc := range []struct {
		path           string
		watch          bool
		want, attempts int
	}{
		{"/always", false, 404, 1}, {"/once", true, 206, 2}, {"/always", true, 404, 2},
	} {
		count.Store(0)
		media, err := app.Registry.Register(up.URL+tc.path, nil, "", ".ts", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		target := media
		if tc.watch {
			target += "?vodPart=37"
		}
		rec := httptest.NewRecorder()
		app.proxy(rec, httptest.NewRequest(http.MethodGet, target, nil), strings.TrimPrefix(media, "/media/"))
		if rec.Code != tc.want || int(count.Load()) != tc.attempts {
			t.Fatalf("unexpected status/attempts: %d/%d", rec.Code, count.Load())
		}
		if !tc.watch {
			continue
		}
		select {
		case raw := <-events:
			var event struct {
				Type          string
				Watch, Status int
			}
			if json.Unmarshal(raw, &event) != nil || event.Type != "vodPart" || event.Watch != 37 || event.Status != tc.want {
				t.Fatalf("unexpected event %s", raw)
			}
		default:
			t.Fatal("missing fragment event")
		}
	}
	select {
	case raw := <-events:
		t.Fatalf("extra event %s", raw)
	default:
	}
}
