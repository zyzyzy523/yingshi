package source

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yingshi/internal/apppaths"
	"yingshi/internal/jsonutil"
)

const noisyPythonSource = `
import sys

print("noise during import")
class Spider:
    def init(self, ext=None):
        print("noise during init", flush=True)
    def homeContent(self, filter=False):
        print("noise during home")
        return {"class": [{"type_id": "1", "type_name": "电影"}], "list": []}
    def categoryContent(self, tid, pg, filter=False, extend=None):
        print("noise during category", tid, pg, flush=True)
        return {"list": [{"vod_id": tid, "vod_name": "tid=" + str(tid) + " pg=" + str(pg)}]}
    def searchContent(self, key, quick=False, pg=1):
        return {"list": []}
    def detailContent(self, ids):
        return {"list": []}
    def playerContent(self, flag, id, vipFlags=None):
        return {"parse": 0, "url": "http://example.com/a.m3u8"}
`

func readReply(t *testing.T, reader *bufio.Reader) map[string]any {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		done <- line
	}()
	select {
	case line := <-done:
		if strings.TrimSpace(line) == "" {
			t.Fatal("host closed without a reply")
		}
		reply, err := jsonutil.DecodeObject([]byte(line))
		if err != nil {
			t.Fatalf("protocol line is not JSON: %q", line)
		}
		return reply
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for host reply")
	}
	return nil
}

// TestPythonHostProtocol regressions: source prints must not corrupt the
// JSON line protocol, and category parameters must be passed through exactly.
func TestPythonHostProtocol(t *testing.T) {
	python := pythonExecutable()
	if python == "" {
		t.Skip("python runtime not available")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "noisy.py")
	if err := os.WriteFile(script, []byte(noisyPythonSource), 0o644); err != nil {
		t.Fatal(err)
	}
	host := filepath.Join(dir, "py_host.py")
	if err := os.WriteFile(host, pyHostScript, 0o644); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(python, host, script, "{}")
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = command.Wait()
	}()
	reader := bufio.NewReader(stdout)

	send := func(request map[string]any) {
		raw, _ := json.Marshal(request)
		if _, err := stdin.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	send(map[string]any{"action": "home", "params": map[string]any{}})
	reply := readReply(t, reader)
	if reply["error"] != nil {
		t.Fatalf("home failed: %v", reply["error"])
	}
	home := reply["result"].(map[string]any)
	classes := home["class"].([]any)
	if len(classes) != 1 || classes[0].(map[string]any)["type_id"] != "1" {
		t.Fatalf("unexpected home result: %v", home)
	}

	send(map[string]any{"action": "category", "params": map[string]any{"tid": "7", "pg": 2}})
	reply = readReply(t, reader)
	if reply["error"] != nil {
		t.Fatalf("category failed: %v", reply["error"])
	}
	items := reply["result"].(map[string]any)["list"].([]any)
	item := items[0].(map[string]any)
	if item["vod_id"] != "7" || !strings.Contains(item["vod_name"].(string), "pg=2") {
		t.Fatalf("category parameters not passed through: %v", item)
	}
}

func TestWoggCatalogMirrorFallback(t *testing.T) {
	if pythonExecutable() == "" {
		t.Skip("python runtime not available")
	}
	old := apppaths.DataRoot
	apppaths.DataRoot = t.TempDir()
	defer func() { apppaths.DataRoot = old }()
	path := filepath.Join(apppaths.DataRoot, "wogg.py")
	if err := os.WriteFile(path, []byte(`
from types import SimpleNamespace

def maccms_category_html():
    pass

class Spider:
    def init(self, ext):
        self.session = SimpleNamespace(hooks={'response': []})
        self.site = {'id': '玩偶', 'type': 'wogg', 'site': ['first', 'second'],
                     'url': 'first', 'session': self.session}
        self.attempts = []

    def read(self, key):
        url = self.site['url']
        self.attempts.append(url)
        if not self.site.get('_url_ok'):
            return {'list': []}
        status = 200 if url == 'second' and key != 'blocked' else 403
        response = SimpleNamespace(status_code=status, content=b'html')
        for hook in self.session.hooks['response']:
            hook(response)
        videos = [{'vod_id': key}] if status == 200 and key != 'empty' else []
        return {'list': videos, 'attempts': self.attempts}

    def categoryContent(self, tid, *_):
        return self.read(tid)

    def searchContent(self, keyword, *_):
        return self.read(keyword)
`), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := newManager()
	defer func() { manager.Close(manager.Clear()) }()
	cfg := map[string]any{"type": "python", "path": path, "key": "wogg"}
	for _, test := range []struct {
		action, key, attempts string
		items                 int
		failed                bool
	}{
		{"category", "1", "first,second", 1, false},
		{"category", "2", "first,second,second", 1, false},
		{"search", "empty", "first,second,second,second", 0, false},
		{"category", "blocked", "first,second,second,second,second,first", 0, true},
		{"category", "2", "first,second,second,second,second,first,second", 1, false},
	} {
		data, err := Query(manager, cfg, test.action, map[string]any{"tid": test.key, "keyword": test.key})
		if err != nil {
			t.Fatalf("%s %s: %v", test.action, test.key, err)
		}
		result := data.(map[string]any)
		var attempts []string
		for _, url := range result["attempts"].([]any) {
			attempts = append(attempts, url.(string))
		}
		if strings.Join(attempts, ",") != test.attempts || len(result["list"].([]any)) != test.items ||
			(result["msg"] != nil) != test.failed {
			t.Fatalf("%s %s: unexpected catalog result %v", test.action, test.key, result)
		}
	}
}

func TestPythonSourceRetriesIncompleteResponses(t *testing.T) {
	if pythonExecutable() == "" {
		t.Skip("python runtime not available")
	}
	var initReads, homeReads, searchReads, playReads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		incomplete := false
		switch r.URL.Path {
		case "/init":
			incomplete = initReads.Add(1) <= 3
		case "/home":
			incomplete = homeReads.Add(1) == 1
		case "/search":
			incomplete = searchReads.Add(1) == 1
		case "/play":
			playReads.Add(1)
			incomplete = true
		}
		if incomplete {
			w.Header().Set("Content-Length", "12")
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	old := apppaths.DataRoot
	apppaths.DataRoot = t.TempDir()
	defer func() { apppaths.DataRoot = old }()
	path := filepath.Join(apppaths.DataRoot, "partial.py")
	err := os.WriteFile(path, []byte(`
from urllib.request import urlopen

class Spider:
    def init(self, ext):
        self.base = ext["upstream"]
        self.fetch("/init")

    def fetch(self, path):
        with urlopen(self.base + path, timeout=5) as response:
            return response.read().decode()

    def homeContent(self, _):
        return {"list": [self.fetch("/home")]}

    def searchContent(self, *_):
        try:
            return {"list": [self.fetch("/search")]}
        except Exception as error:
            raise RuntimeError("source wrapped the read failure") from error

    def detailContent(self, _):
        raise ValueError("invalid field")

    def playerContent(self, *_):
        self.fetch("/play")
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"type": "python", "path": path, "key": "partial",
		"ext": map[string]any{"upstream": upstream.URL}}
	manager := newManager()
	defer func() { manager.Close(manager.Clear()) }()
	if _, err := Query(manager, cfg, "home", nil); err == nil || !strings.Contains(err.Error(), "已自动重试") || initReads.Load() != 3 {
		t.Fatalf("unexpected startup result: %v, %d attempts", err, initReads.Load())
	}
	for _, action := range []string{"home", "search"} {
		data, err := Query(manager, cfg, action, map[string]any{"keyword": "test"})
		if err != nil || data.(map[string]any)["list"].([]any)[0] != "ok" {
			t.Fatalf("%s did not recover: %v, %v", action, data, err)
		}
	}
	if initReads.Load() != 4 || homeReads.Load() != 2 || searchReads.Load() != 2 {
		t.Fatalf("unexpected read counts: init=%d home=%d search=%d", initReads.Load(), homeReads.Load(), searchReads.Load())
	}
	if _, err := Query(manager, cfg, "detail", map[string]any{"id": "sample"}); err == nil || err.Error() != "invalid field" {
		t.Fatalf("ordinary error was changed: %v", err)
	}
	if _, err := Query(manager, cfg, "play", map[string]any{"id": "sample"}); err == nil || playReads.Load() != 1 {
		t.Fatalf("play was retried: %v, %d attempts", err, playReads.Load())
	}
}

func TestPythonCatalogRecoversFromTruncatedChunkedResponse(t *testing.T) {
	python := pythonExecutable()
	if python == "" || exec.Command(python, "-c", "import requests").Run() != nil {
		t.Skip("Python requests not available")
	}
	var reads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Source") != "fixture" {
			t.Error("source header missing")
		}
		body := `{"list":[{"vod_id":"1","vod_name":"Movie"}]}`
		if reads.Add(1) == 1 || r.URL.Path == "/stream" {
			conn, buffer, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			buffer.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n" + body[:2] + "\r\n")
			buffer.Flush()
			return
		}
		io.WriteString(w, body)
	}))
	defer upstream.Close()

	old := apppaths.DataRoot
	apppaths.DataRoot = t.TempDir()
	defer func() { apppaths.DataRoot = old }()
	path := filepath.Join(apppaths.DataRoot, "catalog.py")
	if err := os.WriteFile(path, []byte(`
import json
from urllib.request import Request, urlopen

class Spider:
    def init(self, ext):
        self.url = ext["upstream"]
    def homeContent(self, _):
        try:
            with urlopen(Request(self.url, headers={"X-Source": "fixture"}), timeout=5) as response:
                return json.loads(response.read())
        except Exception:
            return {"list": []}
    def categoryContent(self, *_):
        with urlopen(Request(self.url + "/stream", headers={"X-Source": "fixture"}), timeout=5) as response:
            return {"list": [response.read(2).decode()]}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"type": "python", "path": path, "key": "catalog",
		"ext": map[string]any{"upstream": upstream.URL}}
	manager := newManager()
	defer func() { manager.Close(manager.Clear()) }()
	result, err := Query(manager, cfg, "home", nil)
	if err != nil || len(result.(map[string]any)["list"].([]any)) != 1 || reads.Load() != 2 {
		t.Fatalf("catalog did not recover: %v, %v, %d requests", result, err, reads.Load())
	}
	result, err = Query(manager, cfg, "category", map[string]any{"tid": "1"})
	if err != nil || result.(map[string]any)["list"].([]any)[0] != `{"` || reads.Load() != 3 {
		t.Fatalf("bounded read was altered: %v, %v, %d requests", result, err, reads.Load())
	}
}

// TestJavaScriptHostProtocol checks the same protocol isolation for JS
// sources that write to process.stdout.
func TestJavaScriptHostProtocol(t *testing.T) {
	node := nodeExecutable()
	if node == "" {
		t.Skip("node runtime not available")
	}
	host, err := filepath.Abs(filepath.Join("..", "..", "js_host.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host); err != nil {
		t.Skip("js_host.mjs not found")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "noisy.mjs")
	content := `
process.stdout.write("noise during import\n");
export const __jsEvalReturn = {
  async init(ext) { process.stdout.write("noise during init\n"); },
  async home(filter) { process.stdout.write("noise during home\n"); return {list: []}; },
  async category(tid, pg) { return {list: [{vod_id: tid, vod_name: "pg=" + pg}]}; },
  async search() { return {list: []}; },
  async detail() { return {list: []}; },
  async play() { return {parse: 0, url: "http://example.com/a.m3u8"}; }
};`
	if err := os.WriteFile(script, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	executable, _ := os.Executable()
	command := exec.Command(node, host, script, "{}", "esm", executable, "drpy-http")
	stdin, _ := command.StdinPipe()
	stdout, _ := command.StdoutPipe()
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = command.Wait()
	}()
	reader := bufio.NewReader(stdout)
	raw, _ := json.Marshal(map[string]any{"action": "category", "params": map[string]any{"tid": "9", "pg": 3}})
	if _, err := stdin.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
	reply := readReply(t, reader)
	if reply["error"] != nil {
		t.Fatalf("category failed: %v", reply["error"])
	}
	items := reply["result"].(map[string]any)["list"].([]any)
	item := items[0].(map[string]any)
	if item["vod_id"] != "9" || item["vod_name"] != "pg=3" {
		t.Fatalf("category parameters not passed through: %v", item)
	}
}
