package playback

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yingshi/internal/apppaths"
	"yingshi/internal/source"
)

// The source returns a private URL, then handles GETs independently of the
// host's JSON protocol. No provider accounts or external network are needed.
func TestCatPawMedia(t *testing.T) {
	if !source.NodeAvailable() {
		t.Skip("node runtime not available")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	oldRoot, oldData := apppaths.ResourceRoot, apppaths.DataRoot
	apppaths.ResourceRoot, apppaths.DataRoot = root, t.TempDir()
	defer func() { apppaths.ResourceRoot, apppaths.DataRoot = oldRoot, oldData }()
	script := filepath.Join(apppaths.DataRoot, "proxy.js")
	if err := os.WriteFile(script, []byte(`
import {Readable} from "node:stream";
import {proxy} from "@catpaw/pan";
export default {api(server) {
  server.get("/proxy/:site/:what/:flag/:shareId/:fileId/:end", proxy);
  server.get("/media/:kind/:signature/:file", {}, (req, reply) => {
    if (req.params.signature !== "a/b" || req.query.id !== "1" || req.headers.range !== "bytes=1-3")
      return reply.code(400).send("invalid request");
    reply.code(206).type("video/mp4").headers({"Content-Range":"bytes 1-3/5"});
    return reply.send(Readable.from([Buffer.from([1, 255]), Buffer.from([2])]));
  });
  server.get("/test", () => "private");
  server.post("/play", req => ({parse:0, url:["代理", req.server.address().url + server.prefix + "/media/movie/a%2Fb/test.mp4?id=1"]}));
}};`), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := source.NewManager()
	defer func() { manager.Close(manager.Clear()) }()
	cfg := map[string]any{"type": "js", "path": script, "parse_mode": "always"}
	result, err := source.Query(manager, cfg, "play", nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry(0)
	resolved, err := ResolvePlayback(registry, cfg, result, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := registry.Get(strings.TrimPrefix(resolved["url"].(string), "/media/"))
	if entry == nil || entry.ProxySource != source.Key(cfg) {
		t.Fatalf("missing proxy owner: %#v", entry)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := OpenMedia(ctx, manager, entry, map[string]string{"Range": "bytes=1-3"})
	if err != nil {
		t.Fatal(err)
	}
	if manager.Warm(cfg) {
		t.Error("source should be busy while streaming")
	}
	data, err := io.ReadAll(resp)
	resp.Close()
	if err != nil || resp.StatusCode() != 206 || resp.Header().Get("Content-Range") != "bytes 1-3/5" || string(data) != "\x01\xff\x02" {
		t.Fatalf("bad streamed range: %d %v %v %v", resp.StatusCode(), resp.Header(), data, err)
	}
	if !manager.Warm(cfg) {
		t.Error("source not released after stream closed")
	}
	base, _, _ := strings.Cut(entry.URL, "/media/")
	origin, _, _ := strings.Cut(base, "/catpaw/")
	for target, want := range map[string]int{
		base + "/proxy/baidu/src/down/expired/video/.bin": http.StatusGone,
		base + "/test": http.StatusNotFound,
		base + "/other/baidu/src/down/expired/video/.bin": http.StatusNotFound,
		origin + "/media/movie/a%2Fb/test.mp4?id=1":       http.StatusNotFound,
	} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Errorf("%s: got %d, want %d", target, response.StatusCode, want)
		}
	}
}
