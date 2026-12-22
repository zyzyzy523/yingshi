package server

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/history"
	"yingshi/internal/lan"
	"yingshi/internal/source"
	"yingshi/internal/transcode"
)

func (app *App) get(writer http.ResponseWriter, request *http.Request, isLAN bool, route string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			app.errorResponse(writer, isLAN, errors.New("加载失败，请重试"), http.StatusBadGateway)
		}
	}()
	session := app.session(request, isLAN)
	if isLAN {
		if route == "/login" {
			sendData(writer, []byte(lan.LoginHTML), "text/html; charset=utf-8", http.StatusOK, "no-store")
			return
		}
		if route == "/join" {
			sendData(writer, []byte(lan.JoinHTML), "text/html; charset=utf-8", http.StatusOK, "no-store")
			return
		}
		if route == "/join.js" {
			raw, err := os.ReadFile(filepath.Join(apppaths.StaticDir(), "join.js"))
			if err != nil {
				writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
				return
			}
			sendData(writer, raw, "text/javascript; charset=utf-8", http.StatusOK, "no-store")
			return
		}
		if session == nil {
			if route == "/" || route == "/index.html" {
				redirect(writer, "/login", "")
				return
			}
			writeJSON(writer, map[string]any{"error": "请先登录手机访问"}, http.StatusUnauthorized)
			return
		}
	}
	switch {
	case route == "/api/config":
		app.waitReady()
		cfg, err := app.config()
		if err != nil {
			app.errorResponse(writer, isLAN, err, http.StatusBadGateway)
			return
		}
		settings := map[string]any{}
		if !isLAN {
			state, err := appconfig.ReadSubscriptionState()
			if err != nil {
				state = map[string]any{"active": "", "profiles": map[string]any{}}
			}
			settings["subscription"] = appconfig.SubscriptionSettings(state)
		}
		if isLAN {
			filtered := []any{}
			for _, item := range list(cfg["sources"]) {
				source := object(item)
				entry := map[string]any{}
				for _, key := range []string{"key", "name", "type", "searchable", "enabled"} {
					if value, ok := source[key]; ok {
						entry[key] = value
					}
				}
				filtered = append(filtered, entry)
			}
			cfg = map[string]any{"sources": filtered, "parsers": []any{}}
		}
		csrf := ""
		if session != nil {
			csrf, _ = session["csrf"].(string)
		}
		response := map[string]any{
			"config":            cfg,
			"buffer_multiplier": readBufferMultiplier(),
			"token":             firstNonEmpty(csrf, app.Token),
			"ffmpeg":            hasBinary("ffmpeg"),
			"node":              source.NodeAvailable(),
			"vlc":               app.VLC != nil,
			"platform":          runtime.GOOS,
			"desktop":           !isLAN && app.desktopMode(),
			"mobile_viewer":     isLAN, "source_directory": "",
		}
		if !isLAN {
			response["source_directory"] = apppaths.SourceDir()
		}
		for key, value := range settings {
			response[key] = value
		}
		writeJSON(writer, response, http.StatusOK)
	case route == "/api/health":
		writeJSON(writer, map[string]any{"app": "yingshi", "version": Version}, http.StatusOK)
	case route == "/api/history":
		values, _ := url.ParseQuery(request.URL.RawQuery)
		result, err := history.Listing(intQuery(values, "limit", 50), intQuery(values, "offset", 0), true, !isLAN && app.desktopMode())
		if err != nil {
			app.errorResponse(writer, isLAN, err, http.StatusBadRequest)
			return
		}
		writeJSON(writer, result, http.StatusOK)
	case route == "/api/search-history":
		result, err := history.Searches(nil, false)
		if err != nil {
			app.errorResponse(writer, isLAN, err, http.StatusBadGateway)
			return
		}
		writeJSON(writer, result, http.StatusOK)
	case route == "/api/download" && !isLAN:
		values, _ := url.ParseQuery(request.URL.RawQuery)
		writeJSON(writer, app.downloadStatus(values.Get("id")), http.StatusOK)
	case route == "/api/favorites":
		values, _ := url.ParseQuery(request.URL.RawQuery)
		result, err := history.Favorites(intQuery(values, "limit", 50), intQuery(values, "offset", 0))
		if err != nil {
			app.errorResponse(writer, isLAN, err, http.StatusBadRequest)
			return
		}
		writeJSON(writer, result, http.StatusOK)
	case strings.HasPrefix(route, "/media/"):
		app.proxy(writer, request, strings.TrimPrefix(route, "/media/"))
	case route == "/api/image":
		app.image(writer, request)
	case strings.HasPrefix(route, "/dash/"):
		app.dash(writer, request, strings.TrimPrefix(route, "/dash/"))
	case strings.HasPrefix(route, "/hls/"):
		app.hls(writer, strings.TrimPrefix(route, "/hls/"))
	case route == "/api/native/events":
		if app.Native == nil || !tokenEqual(request.URL.Query().Get("token"), app.Token) {
			writeJSON(writer, map[string]any{"error": "请从应用地址访问"}, http.StatusForbidden)
			return
		}
		app.nativeEvents(writer, request)
	default:
		app.static(writer, request, route)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (app *App) dash(writer http.ResponseWriter, request *http.Request, rest string) {
	key, relative, _ := strings.Cut(rest, "/")
	parent := app.Registry.Get(key)
	if parent == nil {
		writeJSON(writer, map[string]any{"error": "播放地址已过期"}, http.StatusGone)
		return
	}
	base, err := url.Parse(parent.URL)
	if err != nil {
		app.errorResponse(writer, false, err, http.StatusBadGateway)
		return
	}
	reference, err := url.Parse(relative)
	if err != nil {
		app.errorResponse(writer, false, err, http.StatusBadGateway)
		return
	}
	target := base.ResolveReference(reference).String()
	targetURL, _ := url.Parse(target)
	if targetURL.Scheme != base.Scheme || targetURL.Host != base.Host {
		app.errorResponse(writer, false, errors.New("DASH 分片地址无效"), http.StatusBadGateway)
		return
	}
	registered, err := app.mediaAddress(target, parent.Headers, parent.Origin, "", nil, "")
	if err != nil {
		app.errorResponse(writer, false, err, http.StatusBadGateway)
		return
	}
	app.proxy(writer, request, path.Base(registered))
}

func (app *App) hls(writer http.ResponseWriter, rest string) {
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	jid, name := parts[0], parts[1]
	if !isHex24(jid) {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	if name != "index.m3u8" && !(strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts")) {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	body, mime, err := app.Transcode.HLS(jid, name)
	if err != nil {
		status := http.StatusInternalServerError
		var known *transcode.Error
		if errors.As(err, &known) {
			status = known.Status
		}
		writeJSON(writer, map[string]any{"error": err.Error()}, status)
		return
	}
	sendData(writer, body, mime, http.StatusOK, "no-store")
}

func (app *App) static(writer http.ResponseWriter, request *http.Request, route string) {
	relative := strings.TrimPrefix(route, "/")
	if relative == "" {
		relative = "index.html"
	}
	root := apppaths.StaticDir()
	target := filepath.Join(root, filepath.FromSlash(relative))
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil || !strings.HasPrefix(resolved, rootResolved+string(filepath.Separator)) && resolved != rootResolved {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
		return
	}
	mimeType := mimeTypeByExtension(resolved)
	if match := parseRange(request.Header.Get("Range")); match != nil && match.start >= 0 {
		end := len(raw) - 1
		if match.end >= 0 && match.end < end {
			end = match.end
		}
		if match.start > end {
			writeJSON(writer, map[string]any{"error": "Invalid range"}, http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writer.Header().Set("Content-Type", mimeType)
		writer.Header().Set("Content-Range", "bytes "+strconv.Itoa(match.start)+"-"+strconv.Itoa(end)+"/"+strconv.Itoa(len(raw)))
		writer.Header().Set("Content-Length", strconv.Itoa(end-match.start+1))
		writer.Header().Set("Accept-Ranges", "bytes")
		writer.WriteHeader(http.StatusPartialContent)
		_, _ = writer.Write(raw[match.start : end+1])
		return
	}
	sendData(writer, raw, mimeType, http.StatusOK, "no-store")
}

type byteRange struct{ start, end int }

func parseRange(value string) *byteRange {
	if !strings.HasPrefix(value, "bytes=") {
		return nil
	}
	spec := strings.TrimPrefix(value, "bytes=")
	left, right, ok := strings.Cut(spec, "-")
	if !ok || left == "" {
		return nil
	}
	start, err := strconv.Atoi(left)
	if err != nil {
		return nil
	}
	end := -1
	if right != "" {
		parsed, err := strconv.Atoi(right)
		if err != nil {
			return nil
		}
		end = parsed
	}
	return &byteRange{start: start, end: end}
}

func isHex24(value string) bool {
	if len(value) != 24 {
		return false
	}
	for _, r := range value {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

func mimeTypeByExtension(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	case ".icns":
		return "image/icns"
	case ".mp4":
		return "video/mp4"
	case ".woff2":
		return "font/woff2"
	}
	return "application/octet-stream"
}
