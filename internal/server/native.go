package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"yingshi/internal/desktop"
	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/native"
)

var errNativeUnavailable = errors.New("当前平台未启用内置播放器")

func floatValue(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case json.Number:
		parsed, _ := typed.Float64()
		return parsed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	}
	return 0
}

// nativeEvents streams player state to the desktop page over SSE.
func (app *App) nativeEvents(writer http.ResponseWriter, request *http.Request) {
	flusher, ok := writer.(http.Flusher)
	if !ok {
		writeJSON(writer, map[string]any{"error": "当前连接不支持事件流"}, http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Connection", "keep-alive")
	writer.WriteHeader(http.StatusOK)
	flusher.Flush()
	channel, cancel := app.Native.Hub().Subscribe()
	defer cancel()
	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case data, ok := <-channel:
			if !ok {
				return
			}
			if _, err := fmt.Fprintf(writer, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-keepAlive.C:
			if _, err := fmt.Fprint(writer, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-request.Context().Done():
			return
		}
	}
}

// nativePost dispatches the bridge actions used by native-player.js.
func (app *App) nativePost(route string, body map[string]any) (any, error) {
	if action, ok := strings.CutPrefix(route, "/api/native/updates/"); ok {
		if !app.desktopMode() || app.updates == nil {
			return nil, errors.New("请在桌面安装版中检查更新")
		}
		return app.updates.Run(action, app.Shutdown)
	}
	// Window fullscreen is handled by the desktop shell even when the
	// embedded media engine is unavailable (browser playback fallback).
	if route == "/api/native/fullscreen" {
		active, _ := body["active"].(bool)
		active = desktop.Fullscreen(active)
		if app.Native == nil {
			return map[string]any{"fullscreen": active}, nil
		}
		value, err := app.Native.Fullscreen(active)
		return map[string]any{"fullscreen": value}, err
	}
	if app.Native == nil {
		if route == "/api/native/available" {
			return map[string]any{"available": false}, nil
		}
		return nil, errNativeUnavailable
	}
	switch route {
	case "/api/native/local":
		return app.openLocalVideo(body)
	case "/api/native/available":
		return map[string]any{"available": app.Native.Available()}, nil
	case "/api/native/load":
		address := text(body["url"])
		if len(address) > 1 && address[0] == '/' {
			address = fmt.Sprintf("http://127.0.0.1:%d%s", app.Registry.Port(), address)
		}
		var valid string
		if app.desktopMode() && strings.HasPrefix(address, "file:///") {
			file, _, err := localVideo(address)
			if err != nil {
				return nil, err
			}
			valid = file.String()
		} else {
			var err error
			valid, err = httpx.ValidURL(address)
			if err != nil {
				return nil, err
			}
		}
		session := 0
		if value, ok := body["session"]; ok {
			session = jsonutil.Int(value, 0)
		}
		if err := app.Native.Load(valid, floatValue(body["start"]), session, readBufferMultiplier()); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "/api/native/audio":
		return app.Native.Audio(jsonutil.Int(body["session"], -1), text(body["action"]), jsonutil.Int(body["value"], -1))
	case "/api/native/stop":
		return map[string]any{"ok": true}, app.Native.Stop()
	case "/api/native/control":
		return map[string]any{"ok": true}, app.Native.Control(text(body["action"]), body["value"], jsonutil.Int(body["session"], 0), jsonutil.Int(body["seekSeq"], 0))
	case "/api/native/bounds":
		loading, _ := body["loading"].(bool)
		pip, _ := body["pip"].(bool)
		bounds := native.Bounds{
			Loading: loading, Session: jsonutil.Int(body["session"], 0),
			Contain: text(body["fit"]) != "cover",
			X:       floatValue(body["x"]), Y: floatValue(body["y"]),
			Width: floatValue(body["width"]), Height: floatValue(body["height"]),
			Ratio: floatValue(body["ratio"]), Seq: jsonutil.Int(body["seq"], 0),
		}
		if visible, ok := body["visible"].(bool); ok {
			bounds.Visible = visible
			bounds.PiP = visible && pip
		}
		return map[string]any{"ok": true}, app.Native.Bounds(bounds)
	}
	return map[string]any{"error": "Not found"}, nil
}
