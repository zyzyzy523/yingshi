// Package server exposes the local HTTP API and the phone viewer.
package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/jsonutil"
	"yingshi/internal/lan"
	"yingshi/internal/native"
	"yingshi/internal/playback"
	"yingshi/internal/source"
	"yingshi/internal/transcode"
	"yingshi/internal/update"
)

// Version is reported by the health endpoint and shown in settings.
var Version = "1.0.11"

// NativePlayer is a platform media engine (embedded libVLC or the bundled
// VLC application).
type NativePlayer interface {
	Play(address, title string) error
}

// NativePlayerStatus is implemented when the native player can report the
// lifecycle of its last hand-off.
type NativePlayerStatus interface {
	Status() map[string]any
}

// App wires the HTTP handlers to the media, source, transcode and LAN
// services.
type App struct {
	Token     string
	Registry  *playback.Registry
	Sources   *source.Manager
	Transcode *transcode.Manager
	LAN       *lan.Access
	VLC       NativePlayer
	Native    *native.Controller
	Ready     *sync.WaitGroup
	Shutdown  func()
	updates   *update.Manager

	imageMu         sync.Mutex
	imageCache      map[string]imageEntry
	imageFlight     map[string]*imageFlight
	imageWrites     int
	segmentMu       sync.Mutex
	segmentCache    map[string]segmentEntry
	downloadMu      sync.Mutex
	downloads       map[string]*downloadJob
	downloadWorkers int
	downloadSlots   chan struct{}
	downloadStore   string
	downloadWG      sync.WaitGroup
	downloadsClosed bool
}

type imageEntry struct {
	until time.Time
	raw   []byte
	mime  string
}

// imageFlight deduplicates concurrent fetches of the same cover.
type imageFlight struct {
	done chan struct{}
	raw  []byte
	mime string
	err  error
}

type segmentEntry struct {
	until time.Time
	raw   []byte
}

func readBufferMultiplier() int {
	raw, err := os.ReadFile(apppaths.BufferSettingsPath())
	var settings struct {
		Multiplier int `json:"multiplier"`
	}
	if err != nil || json.Unmarshal(raw, &settings) != nil || settings.Multiplier < 1 || settings.Multiplier > 5 {
		return 1
	}
	return settings.Multiplier
}

// New creates the application with a fresh per-process token.
func New(registry *playback.Registry, sources *source.Manager, transcoder *transcode.Manager) *App {
	buffer := make([]byte, 32)
	_, _ = rand.Read(buffer)
	return &App{
		updates:  update.New(Version),
		Token:    base64.RawURLEncoding.EncodeToString(buffer),
		Registry: registry, Sources: sources, Transcode: transcoder,
		imageCache: map[string]imageEntry{}, imageFlight: map[string]*imageFlight{},
		segmentCache: map[string]segmentEntry{}, downloads: map[string]*downloadJob{},
		downloadWorkers: readDownloadWorkers(),
		downloadSlots:   make(chan struct{}, maxDownloadWorkers),
	}
}

// Clear implements appconfig.Replacer.
func (app *App) Clear() []any { return app.Sources.Clear() }

// Close implements appconfig.Replacer.
func (app *App) Close(removed []any) { app.Sources.Close(removed) }

// MainHandler serves the loopback administration interface.
func (app *App) MainHandler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		app.serve(writer, request, false)
	})
}

// ViewerHandler serves the authenticated LAN interface.
func (app *App) ViewerHandler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		app.serve(writer, request, true)
	})
}

func (app *App) serve(writer http.ResponseWriter, request *http.Request, isLAN bool) {
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("X-Frame-Options", "DENY")
	writer.Header().Set("Referrer-Policy", "same-origin")
	writer.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self'; worker-src 'self' blob:; frame-src http: https:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
	path := request.URL.Path
	if !safeHost(request, isLAN) || (!safeBrowser(request) && !(isLAN && path == "/join")) {
		writeJSON(writer, map[string]any{"error": "请从应用地址访问"}, http.StatusForbidden)
		return
	}
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		app.get(writer, request, isLAN, path)
	case http.MethodPost:
		app.post(writer, request, isLAN, path)
	default:
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
	}
}

func safeHost(request *http.Request, isLAN bool) bool {
	local, ok := request.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return true
	}
	host, port, err := net.SplitHostPort(local.String())
	if err != nil {
		return true
	}
	names := []string{"127.0.0.1", "localhost"}
	if isLAN {
		names = append(names, host)
	}
	for _, name := range names {
		if request.Host == name+":"+port {
			return true
		}
	}
	return false
}

func safeBrowser(request *http.Request) bool {
	if request.Header.Get("X-YingShi-Relay") == "1" && strings.HasPrefix(request.URL.Path, "/api/") {
		return false
	}
	if request.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := request.Header.Get("Origin")
	return origin == "" || origin == "http://"+request.Host
}

func writeJSON(writer http.ResponseWriter, value any, status int) {
	raw, err := jsonutil.Marshal(value)
	if err != nil {
		raw = []byte(`{"error":"响应编码失败"}`)
		status = http.StatusInternalServerError
	}
	sendData(writer, raw, "application/json; charset=utf-8", status, "no-store")
}

func sendData(writer http.ResponseWriter, body []byte, mime string, status int, cache string) {
	writer.Header().Set("Content-Type", mime)
	writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
	writer.Header().Set("Cache-Control", cache)
	if status >= 400 {
		writer.Header().Set("Connection", "close")
	}
	writer.WriteHeader(status)
	_, _ = writer.Write(body)
}

func redirect(writer http.ResponseWriter, target, cookie string) {
	writer.Header().Set("Location", target)
	if cookie != "" {
		writer.Header().Set("Set-Cookie", cookie)
	}
	writer.Header().Set("Content-Length", "0")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusSeeOther)
}

func text(value any) string {
	if value == nil {
		return ""
	}
	return jsonutil.Text(value)
}

func object(value any) map[string]any {
	item, _ := value.(map[string]any)
	return item
}

func list(value any) []any {
	items, _ := value.([]any)
	return items
}

func (app *App) config() (map[string]any, error) { return appconfig.Load() }

func findSource(cfg map[string]any, key string) map[string]any {
	for _, item := range list(cfg["sources"]) {
		source := object(item)
		if text(source["key"]) == key {
			return source
		}
	}
	return nil
}

func findParser(cfg map[string]any, key string) map[string]any {
	for _, item := range list(cfg["parsers"]) {
		parser := object(item)
		if text(parser["key"]) == key {
			return parser
		}
	}
	return nil
}

func (app *App) session(request *http.Request, isLAN bool) map[string]any {
	if !isLAN || app.LAN == nil {
		return nil
	}
	cookie, err := request.Cookie(lan.CookieName)
	if err != nil {
		return nil
	}
	return app.LAN.Session(cookie.Value)
}

func (app *App) errorMessage(isLAN bool, err error) string {
	if isLAN {
		var known *playback.Error
		if !errors.As(err, &known) {
			return "加载失败，请重试或在电脑端检查站源和线路。"
		}
	}
	return err.Error()
}

func (app *App) errorResponse(writer http.ResponseWriter, isLAN bool, err error, status int) {
	body := map[string]any{"error": app.errorMessage(isLAN, err)}
	var known *playback.Error
	if errors.As(err, &known) {
		body["code"] = known.Code
	}
	writeJSON(writer, body, status)
}

func (app *App) waitReady() {
	if app.Ready != nil {
		app.Ready.Wait()
	}
}

func intQuery(values map[string][]string, key string, fallback int) int {
	if items, ok := values[key]; ok && len(items) > 0 {
		if parsed, err := strconv.Atoi(items[0]); err == nil {
			return parsed
		}
	}
	return fallback
}

func hasBinary(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func (app *App) desktopMode() bool { return os.Getenv("TVBOX_DESKTOP") == "1" }

// ReadBody decodes a JSON object request body with the 1 MiB limit.
func ReadBody(request *http.Request) (map[string]any, error) {
	size, err := strconv.ParseInt(request.Header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 || size > 1024*1024 {
		return nil, errors.New("请求长度无效")
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, size))
	if err != nil {
		return nil, err
	}
	value, err := jsonutil.DecodeAny(raw)
	if err != nil {
		return nil, errors.New("请求格式无效")
	}
	body, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("请求格式无效")
	}
	return body, nil
}

func tokenEqual(given, expected string) bool {
	return expected != "" && subtle.ConstantTimeCompare([]byte(given), []byte(expected)) == 1
}

func contentType(request *http.Request) string {
	value, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return value
}
