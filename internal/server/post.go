package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/history"
	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/playback"
	"yingshi/internal/source"
	"yingshi/internal/tvbox"
)

var viewerActions = map[string]bool{
	"/api/query": true, "/api/search": true, "/api/history": true, "/api/history/delete": true,
	"/api/history/clear": true, "/api/search-history": true, "/api/search-history/clear": true,
	"/api/favorites": true, "/api/favorites/check": true, "/api/favorites/delete": true,
	"/api/playback-settings/get": true, "/api/playback-settings": true, "/api/playback-settings/reset": true,
	"/api/direct": true, "/api/transcode": true, "/api/media-info": true, "/api/media-codecs": true,
	"/api/touch": true, "/api/stop": true, "/api/logout": true,
}

func (app *App) post(writer http.ResponseWriter, request *http.Request, isLAN bool, route string) {
	if isLAN && route == "/api/login" {
		app.login(writer, request)
		return
	}
	if isLAN && route == "/api/pair" {
		app.pair(writer, request)
		return
	}
	session := app.session(request, isLAN)
	expected := ""
	if session != nil {
		expected = text(session["csrf"])
	} else if !isLAN {
		expected = app.Token
	}
	if !tokenEqual(request.Header.Get("X-TVBox-Token"), expected) {
		writeJSON(writer, map[string]any{"error": "请重新打开应用或登录"}, http.StatusForbidden)
		return
	}
	if isLAN && !viewerActions[route] {
		writeJSON(writer, map[string]any{"error": "请在电脑端管理站源和高级设置"}, http.StatusForbidden)
		return
	}
	body, err := ReadBody(request)
	if err != nil {
		app.errorResponse(writer, isLAN, err, http.StatusBadRequest)
		return
	}
	if route == "/api/search" {
		app.search(writer, request, body, isLAN)
		return
	}
	if route == "/api/quit" {
		if !app.desktopMode() {
			writeJSON(writer, map[string]any{"error": "Not found"}, http.StatusNotFound)
			return
		}
		writeJSON(writer, map[string]any{"ok": true}, http.StatusOK)
		if app.Shutdown != nil {
			go app.Shutdown()
		}
		return
	}
	if route == "/api/logout" && isLAN {
		if identity, ok := session["identity"].(string); ok {
			app.LAN.Logout(identity)
		}
		redirect(writer, "/login", "yingshi_session=; Path=/; HttpOnly; SameSite=Strict; Max-Age=0")
		return
	}
	result, _, err := app.dispatchPost(request.Context(), route, body, session)
	if err != nil {
		app.errorResponse(writer, isLAN, err, http.StatusBadRequest)
		return
	}
	writeJSON(writer, result, http.StatusOK)
}

func (app *App) dispatchPost(ctx context.Context, route string, body map[string]any, session map[string]any) (any, bool, error) {
	if strings.HasPrefix(route, "/api/native/") {
		result, err := app.nativePost(route, body)
		return result, false, err
	}
	switch route {
	case "/api/network":
		return app.LAN.Status(), false, nil
	case "/api/network/save":
		result, err := app.LAN.Configure(body)
		return result, false, err
	case "/api/network/pair":
		result, err := app.LAN.CreatePairing()
		return result, false, err
	case "/api/buffer/settings":
		value := floatValue(body["multiplier"])
		if value < 1 || value > 5 || value != float64(int(value)) {
			return nil, false, errors.New("缓存倍数应为 1 到 5 的整数")
		}
		settings := map[string]int{"multiplier": int(value)}
		return settings, false, appconfig.WriteAtomic(apppaths.BufferSettingsPath(), settings)
	case "/api/download/settings":
		return app.downloadSettings(), false, nil
	case "/api/download/settings/save":
		if err := app.saveDownloadSettings(body["workers"]); err != nil {
			return nil, false, err
		}
		return app.downloadSettings(), false, nil
	case "/api/history":
		if text(body["kind"]) == "local" && (session != nil || !app.desktopMode()) {
			return nil, false, errors.New("本地文件仅在桌面端播放")
		}
		result, err := history.Save(body)
		return result, false, err
	case "/api/history/delete":
		id, ok := body["id"].(string)
		if !ok || id == "" {
			return nil, false, errors.New("缺少历史记录标识")
		}
		result, err := history.Remove(&id, true)
		return result, false, err
	case "/api/history/clear":
		result, err := history.Remove(nil, false)
		return result, false, err
	case "/api/search-history":
		keyword := text(body["keyword"])
		result, err := history.Searches(&keyword, false)
		return result, false, err
	case "/api/search-history/clear":
		result, err := history.Searches(nil, true)
		return result, false, err
	case "/api/search-history/delete":
		result, err := history.RemoveSearch(text(body["keyword"]))
		return result, false, err
	case "/api/download":
		origin := downloadOrigin{Source: text(body["source"]), Line: text(body["line"]), Episode: text(body["episode"])}
		result, err := app.startDownload(text(body["media"]), text(body["title"]), origin)
		return result, false, err
	case "/api/download/resume":
		result, err := app.resumeDownload(text(body["id"]))
		return result, false, err
	case "/api/download/pause":
		return map[string]any{"ok": true}, false, app.pauseDownload(text(body["id"]))
	case "/api/download/folder":
		return map[string]any{"ok": true}, false, app.openDownloadDirectory()
	case "/api/download/cancel":
		return app.cancelDownload(text(body["id"])), false, nil
	case "/api/download/delete":
		return map[string]any{"ok": true}, false, app.deleteDownloadRecord(text(body["id"]))
	case "/api/favorites":
		result, err := history.SaveFavorite(body)
		return result, false, err
	case "/api/favorites/check":
		result, err := history.FavoriteStatus(text(body["source"]), text(body["video_id"]))
		return result, false, err
	case "/api/favorites/delete":
		result, err := history.RemoveFavorite(text(body["id"]))
		return result, false, err
	case "/api/playback-settings/get":
		result, err := history.Settings(text(body["source"]), text(body["video_id"]))
		return result, false, err
	case "/api/playback-settings":
		result, err := history.SaveSettings(body)
		return result, false, err
	case "/api/playback-settings/reset":
		result, err := history.ResetSettings(text(body["source"]), text(body["video_id"]))
		return result, false, err
	case "/api/config/import":
		catalog := map[string]any{}
		incoming, err := appconfig.ReadConfigURL(text(body["url"]), text(body["line"]), catalog)
		if err != nil {
			return nil, false, err
		}
		current, err := app.config()
		if err != nil {
			return nil, false, err
		}
		result := map[string]any{
			"config":   appconfig.PreserveAvailability(incoming, current),
			"warnings": tvbox.CompatibilityWarnings(incoming),
		}
		for key, value := range catalog {
			result[key] = value
		}
		return result, false, nil
	case "/api/config/normalize":
		var incoming map[string]any
		if raw, ok := body["text"].(string); ok {
			document, err := tvbox.LoadDocument([]byte(raw))
			if err != nil {
				return nil, false, err
			}
			incoming = document
		} else {
			value, ok := body["config"].(map[string]any)
			if !ok {
				return nil, false, errors.New("配置需要是 JSON 对象")
			}
			incoming = value
		}
		normalized, err := tvbox.Normalize(incoming, "")
		if err != nil {
			return nil, false, err
		}
		if err := appconfig.Validate(normalized); err != nil {
			return nil, false, err
		}
		return map[string]any{"config": normalized, "warnings": tvbox.CompatibilityWarnings(normalized)}, false, nil
	case "/api/config/subscription":
		result, err := appconfig.UpdateSubscription(body, false, app)
		return result, false, err
	case "/api/config/refresh":
		result, err := appconfig.UpdateSubscription(nil, false, app)
		return result, false, err
	case "/api/config":
		incoming, ok := body["config"].(map[string]any)
		if !ok {
			return nil, false, errors.New("配置需要是 JSON 对象")
		}
		normalized, err := tvbox.Normalize(incoming, "")
		if err != nil {
			return nil, false, err
		}
		if err := appconfig.Validate(normalized); err != nil {
			return nil, false, err
		}
		if err := appconfig.SaveSourceConfig(normalized, app); err != nil {
			return nil, false, err
		}
		return map[string]any{"ok": true, "config": normalized, "warnings": tvbox.CompatibilityWarnings(normalized)}, false, nil
	case "/api/sources/order":
		return app.reorderSources(body)
	case "/api/search":
		// Handled by the streaming writer in post().
		return map[string]any{"ok": true}, false, nil
	case "/api/query":
		return app.querySource(ctx, body)
	case "/api/direct":
		headers, err := cleanHeaderValue(body["headers"])
		if err != nil {
			return nil, false, err
		}
		address, err := app.mediaAddress(text(body["url"]), headers, "", "", nil, "")
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"url": address}, false, nil
	case "/api/transcode":
		return app.startTranscode(body)
	case "/api/media-info":
		key := lastSegment(text(body["media"]))
		info, err := app.Registry.MediaInfo(key)
		return info, false, err
	case "/api/media-codecs":
		key := lastSegment(text(body["media"]))
		codecs, err := app.Registry.MediaCodecs(key)
		return codecs, false, err
	case "/api/touch":
		app.Transcode.Touch(text(body["job"]))
		return map[string]any{"ok": true}, false, nil
	case "/api/stop":
		app.Transcode.Stop(text(body["job"]))
		return map[string]any{"ok": true}, false, nil
	case "/api/vlc-play":
		if app.VLC == nil {
			return nil, false, errors.New("当前平台未启用 VLC 播放器")
		}
		address := text(body["url"])
		if strings.HasPrefix(address, "/") {
			address = fmt.Sprintf("http://127.0.0.1:%d%s", app.Registry.Port(), address)
		}
		address = tvbox.HTTPURL(address)
		valid, err := httpx.ValidURL(address)
		if err != nil {
			return nil, false, err
		}
		if err := app.VLC.Play(valid, text(body["title"])); err != nil {
			return nil, false, err
		}
		return map[string]any{"opened": true}, false, nil
	case "/api/vlc-status":
		if reporter, ok := app.VLC.(NativePlayerStatus); ok {
			return reporter.Status(), false, nil
		}
		return map[string]any{"supported": false}, false, nil
	}
	return map[string]any{"error": "Not found"}, false, nil
}

func lastSegment(value string) string {
	if index := strings.LastIndexByte(value, '/'); index >= 0 {
		return value[index+1:]
	}
	return value
}

func (app *App) reorderSources(body map[string]any) (any, bool, error) {
	keys := []string{}
	for _, item := range list(body["keys"]) {
		key, ok := item.(string)
		if !ok {
			return nil, false, errors.New("站源列表已变化，请重新打开源管理后排序")
		}
		keys = append(keys, key)
	}
	appconfig.ConfigLock.Lock()
	defer appconfig.ConfigLock.Unlock()
	cfg, err := appconfig.LoadLocked()
	if err != nil {
		return nil, false, err
	}
	byKey := map[string]map[string]any{}
	for _, item := range list(cfg["sources"]) {
		entry := object(item)
		byKey[text(entry["key"])] = entry
	}
	if len(keys) != len(byKey) {
		return nil, false, errors.New("站源列表已变化，请重新打开源管理后排序")
	}
	seen := map[string]bool{}
	ordered := []any{}
	for _, key := range keys {
		entry, ok := byKey[key]
		if !ok || seen[key] {
			return nil, false, errors.New("站源列表已变化，请重新打开源管理后排序")
		}
		seen[key] = true
		ordered = append(ordered, entry)
	}
	cfg["sources"] = ordered
	if err := appconfig.WriteAtomic(apppaths.ConfigPath(), cfg); err != nil {
		return nil, false, err
	}
	return map[string]any{"ok": true}, false, nil
}

func (app *App) querySource(ctx context.Context, body map[string]any) (any, bool, error) {
	action := text(body["action"])
	switch action {
	case "home", "category", "search", "detail", "play":
	default:
		return nil, false, errors.New("未知操作")
	}
	cfg, err := app.config()
	if err != nil {
		return nil, false, err
	}
	sourceConfig := findSource(cfg, text(body["source"]))
	if sourceConfig == nil {
		return nil, false, errors.New("未找到站源")
	}
	if unavailable := tvbox.SourceUnavailable(sourceConfig); unavailable != "" {
		return nil, false, errors.New(unavailable)
	}
	if (action == "home" || action == "category" || action == "search") && !appconfig.SourceEnabled(sourceConfig) {
		return nil, false, errors.New("此站源已禁用")
	}
	result, err := source.QueryContext(ctx, app.Sources, sourceConfig, action, object(body["params"]))
	if err != nil {
		return nil, false, err
	}
	if encoded, ok := result.(string); ok {
		if decoded, err := jsonutil.DecodeAny([]byte(encoded)); err == nil {
			result = decoded
		}
	}
	if action == "play" {
		result, err = playback.ResolvePlayback(app.Registry, sourceConfig, result, cfg)
		if err != nil {
			return nil, false, err
		}
	}
	return result, false, nil
}

func (app *App) startTranscode(body map[string]any) (any, bool, error) {
	key := lastSegment(text(body["media"]))
	info, err := app.Registry.MediaInfo(key)
	if err != nil {
		return nil, false, err
	}
	duration := 0.0
	if value, ok := info["duration"].(float64); ok {
		duration = value
	}
	live, _ := info["live"].(bool)
	vod := duration > 0 && !live
	seek := 0.0
	if value, ok := body["seek"]; ok {
		switch typed := value.(type) {
		case jsonNumber:
			seek, _ = typed.Float64()
		case float64:
			seek = typed
		case string:
			seek, _ = strconv.ParseFloat(typed, 64)
		}
	}
	codec := text(body["codec"])
	if codec == "" {
		codec = "h264"
	}
	result, err := app.Transcode.Start(key, duration, vod, codec, seek)
	return result, false, err
}

type jsonNumber interface {
	Int64() (int64, error)
	Float64() (float64, error)
	String() string
}

func cleanHeaderValue(value any) (map[string]string, error) {
	if value == nil {
		return nil, nil
	}
	return cleanHeaders(value)
}
