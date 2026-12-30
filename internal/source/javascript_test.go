package source

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"yingshi/internal/apppaths"
)

// Exercise the same ESM export and route protocol as a bundled CatPaw source.
// The tests must work from a clean checkout without a live site or npm install.
const routeSource = `
import _axios from "axios";
import { load } from "cheerio";
import { ua, init, detail as panDetail, proxy, play } from "@catpaw/pan";
import { getPanInfos } from "@catpaw/pan";
import http from "http";
import https from "https";
const client = _axios.create({
  httpAgent: new http.Agent({keepAlive:false}),
  httpsAgent: new https.Agent({rejectUnauthorized:false}),
  timeout: 3000, proxy: false
});
const site = {
  meta: {key:"fixture", name:"Fixture", type:3},
  api: async fastify => {
    let base, count = 0;
    fastify.get("/proxy/:site/:what/:flag/:shareId/:fileId/:end", proxy);
    fastify.post("/init", async (request, reply) => {
      await init(request, reply);
      base = await request.server.db.getObjectDefault("/base", "");
      count++;
    });
    fastify.post("/home", async () => {
      const {data} = await client.get(base + "/home", {responseType:"json"});
      return {name:data.name, count};
    });
    fastify.post("/category", async ({body}) => ({id:body.id, page:body.page, genre:body.filters.genre}));
    fastify.post("/search", async ({body}) => {
      const {data, status} = await client.get(base + "/search", {
        params:{keyword:body.wd}, headers:{"User-Agent":"fixture"},
        responseType:"arraybuffer", maxContentLength:4, validateStatus:() => true
      });
      return {hex:Buffer.from(data).toString("hex"), status, page:body.page};
    });
    fastify.post("/detail", {}, async (request, reply) => {
      const $ = load('<article><a href="/one">A &amp; B</a></article>');
      const links = $("article").map((_, el) => $(el).find("a").attr("href") + $("a").text()).get();
      const pan = getPanInfos().find(item => item.key === "quark");
      if (!ua || typeof play !== "function" || getPanEnabled(pan.key) || request.server.config.base !== base)
        throw Error("CatPaw 初始化失败");
      return reply.send({id:request.body.id, links, name:pan.name, detail:await panDetail([], request)});
    });
    fastify.post("/play", async ({body}) => {
      if (body.id !== "opaque:1" || body.flag !== "line") throw Error("播放 ID 无效");
      return {parse:0, url:["高清","https://fixture.test/a.mp4","标清","https://fixture.test/b.mp4"]};
    });
  }
};
export {site as default};
`

func TestJavaScriptRouteSource(t *testing.T) {
	if nodeExecutable() == "" {
		t.Skip("node runtime not available")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	oldRoot, oldData := apppaths.ResourceRoot, apppaths.DataRoot
	apppaths.ResourceRoot, apppaths.DataRoot = root, t.TempDir()
	defer func() { apppaths.ResourceRoot, apppaths.DataRoot = oldRoot, oldData }()

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/home":
			io.WriteString(w, `{"name":"推荐"}`)
		case "/search":
			if r.UserAgent() != "fixture" {
				t.Errorf("unexpected user agent %q", r.UserAgent())
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusPartialContent)
			out := gzip.NewWriter(w)
			defer out.Close()
			if r.URL.Query().Get("keyword") == "中文 & +" {
				out.Write([]byte{0, 0xff, 0x80, 1})
			} else {
				io.WriteString(out, "oversized")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, routeSource)
	}))
	defer remote.Close()
	local := filepath.Join(apppaths.DataRoot, "站源 test.js")
	if err := os.WriteFile(local, []byte(routeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apppaths.DataRoot, "package.json"), []byte(`{"type":"commonjs"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{"local": local, "remote": remote.URL + "/source.js"} {
		t.Run(name, func(t *testing.T) {
			manager := newManager()
			defer func() { manager.Close(manager.Clear()) }()
			cfg := map[string]any{"type": "js", "path": path, "ext": map[string]any{
				"base": upstream.URL,
				"pans": map[string]any{"list": []any{map[string]any{"key": "quark", "name": "测试盘", "enable": false}}},
			}}
			check := func(action string, params map[string]any, want string) {
				t.Helper()
				got, err := Query(manager, cfg, action, params)
				if err != nil || text(got) != want {
					t.Fatalf("%s: got %v, %v, want %s", action, got, err, want)
				}
			}
			check("home", nil, `{"count":1,"name":"推荐"}`)
			check("category", map[string]any{"tid": "recent", "pg": 2, "extend": map[string]any{"genre": "动作"}}, `{"genre":"动作","id":"recent","page":2}`)
			check("search", map[string]any{"keyword": "中文 & +", "pg": 3}, `{"hex":"00ff8001","page":3,"status":206}`)
			check("detail", map[string]any{"id": "0123"}, `{"detail":{"froms":"","links":[],"urls":""},"id":"0123","links":["/oneA \u0026 B"],"name":"测试盘"}`)
			if _, err := Query(manager, cfg, "search", map[string]any{"keyword": "large"}); err == nil || !strings.Contains(err.Error(), "maxContentLength") {
				t.Fatalf("expected response size error, got %v", err)
			}
			if _, err := Query(manager, cfg, "play", nil); err == nil || err.Error() != "播放 ID 无效" {
				t.Fatalf("unexpected route error: %v", err)
			}
			check("play", map[string]any{"flag": "line", "id": "opaque:1"}, `{"parse":0,"url":"https://fixture.test/a.mp4"}`)
		})
	}
}

func TestJavaScriptSpiderWithLocalAxios(t *testing.T) {
	node := nodeExecutable()
	if node == "" {
		t.Skip("node runtime not available")
	}
	dir := t.TempDir()
	pkg := filepath.Join(dir, "node_modules", "axios")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "index.js"), []byte(`module.exports = {name: "local"};`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "search.mjs")
	if err := os.WriteFile(script, []byte(`
import axios from "axios";
export default {
  api() { throw Error("not a route source"); },
  searchContent(keyword) { return {name:axios.name, keyword}; }
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "../../js_host.mjs", script, "{}", "esm")
	cmd.Stdin = strings.NewReader(`{"action":"search","params":{"keyword":"词"}}` + "\n")
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != `{"result":{"name":"local","keyword":"词"}}` {
		t.Fatalf("standalone Spider or local dependency failed: %s, %v", out, err)
	}
}
