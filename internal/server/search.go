package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"yingshi/internal/appconfig"
	"yingshi/internal/jsonutil"
	"yingshi/internal/source"
)

// API sources don't launch interpreters and have their own worker queue.
const apiSearchWorkers = 18

func (app *App) search(writer http.ResponseWriter, request *http.Request, body map[string]any, isLAN bool) {
	invalid := func() {
		app.errorResponse(writer, isLAN, errors.New("搜索参数无效"), http.StatusBadRequest)
	}
	keyword, ok := body["keyword"].(string)
	if !ok || strings.TrimSpace(keyword) == "" {
		invalid()
		return
	}
	page := 1
	if value, present := body["pg"]; present {
		number, ok := value.(json.Number)
		if !ok {
			invalid()
			return
		}
		parsed, err := number.Int64()
		if err != nil || parsed < 1 {
			invalid()
			return
		}
		page = int(parsed)
	}
	rawKeys, ok := body["sources"].([]any)
	if !ok {
		invalid()
		return
	}
	keys := make([]string, 0, len(rawKeys))
	for _, item := range rawKeys {
		key, ok := item.(string)
		if !ok {
			invalid()
			return
		}
		keys = append(keys, key)
	}
	cfg, err := app.config()
	if err != nil {
		app.errorResponse(writer, isLAN, err, http.StatusBadGateway)
		return
	}
	sources := map[string]map[string]any{}
	for _, item := range list(cfg["sources"]) {
		entry := object(item)
		searchable := strings.ToLower(textDefaultValue(entry["searchable"], "true")) != "false" &&
			strings.ToLower(textDefaultValue(entry["searchable"], "true")) != "0"
		if appconfig.SourceEnabled(entry) && searchable {
			sources[text(entry["key"])] = entry
		}
	}
	cards, _ := body["cards"].(bool)
	params := map[string]any{"keyword": strings.TrimSpace(keyword), "pg": page, "cards": cards}

	writer.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Connection", "close")
	writer.WriteHeader(http.StatusOK)
	flusher, _ := writer.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var warm, scripts, apis []string
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		switch sources[key]["type"] {
		case "python", "js":
			if app.Sources.Warm(sources[key]) {
				warm = append(warm, key)
			} else {
				scripts = append(scripts, key)
			}
		default:
			apis = append(apis, key)
		}
	}
	// Keep backpressure on slow readers instead of buffering all result sets.
	results := make(chan []byte, 2)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	var group sync.WaitGroup
	start := func(keys []string, limit, spares int) {
		initial := min(limit, len(keys))
		var mu sync.Mutex
		settled := make(chan struct{})
		var first sync.Once
		settle := func() { first.Do(func() { close(settled) }) }
		worker := func(fromEnd bool) {
			for ctx.Err() == nil {
				mu.Lock()
				if len(keys) == 0 {
					mu.Unlock()
					return
				}
				var key string
				if fromEnd {
					// Nearby sources often share the same slow upstream.
					key = keys[len(keys)-1]
					keys = keys[:len(keys)-1]
				} else {
					key = keys[0]
					keys = keys[1:]
				}
				if len(keys) == 0 {
					settle()
				}
				mu.Unlock()
				line, found := app.searchLine(ctx, sources, key, params, isLAN)
				if found {
					settle()
				}
				select {
				case results <- line:
				case <-ctx.Done():
					return
				}
			}
		}
		// If all initial sources are slow, let later sources try without
		// waiting for a timeout. Never delay the end of a small/empty search.
		if spares > 0 && len(keys) > limit {
			group.Go(func() {
				select {
				case <-settled:
				case <-ctx.Done():
				case <-time.After(1200 * time.Millisecond):
					for range spares {
						group.Go(func() { worker(true) })
					}
				}
			})
		}
		for range initial {
			group.Go(func() { worker(false) })
		}
	}
	start(append(warm, scripts...), source.SearchWorkers, source.SearchSpareWorkers)
	start(apis, apiSearchWorkers, 0)
	go func() {
		group.Wait()
		close(results)
	}()
	heartbeat := time.NewTicker(time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case line, ok := <-results:
			if !ok {
				return
			}
			if _, err := writer.Write(line); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-heartbeat.C:
			if _, err := writer.Write([]byte("\n")); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-ctx.Done():
			return
		}
	}
}

func textDefaultValue(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	return text(value)
}

func (app *App) searchLine(ctx context.Context, sources map[string]map[string]any, key string, params map[string]any, isLAN bool) ([]byte, bool) {
	encode := func(value map[string]any) []byte {
		raw, err := jsonutil.Marshal(value)
		if err != nil {
			raw = []byte(`{"source":"` + key + `","error":"结果编码失败"}`)
		}
		return append(raw, '\n')
	}
	sourceConfig, ok := sources[key]
	if !ok {
		return encode(map[string]any{"source": key, "error": "站源已关闭搜索或已移除"}), false
	}
	copied := map[string]any{}
	for name, value := range params {
		copied[name] = value
	}
	result, err := source.QueryContext(ctx, app.Sources, sourceConfig, "search", copied)
	if err != nil {
		return encode(map[string]any{"source": key, "error": app.errorMessage(isLAN, err)}), false
	}
	if encoded, ok := result.(string); ok {
		decoded, err := jsonutil.DecodeAny([]byte(encoded))
		if err != nil {
			return encode(map[string]any{"source": key, "error": "站源返回无效结果"}), false
		}
		result = decoded
	}
	data := object(result)
	items := list(data["list"])
	if params["cards"] == true && items != nil {
		for _, item := range items {
			card := object(item)
			for field := range card {
				switch field {
				case "vod_id", "vod_name", "vod_pic", "vod_remarks", "vod_actor", "vod_year", "vod_area", "type_name":
				default:
					delete(card, field)
				}
			}
		}
		result = map[string]any{"list": items, "pagecount": data["pagecount"], "msg": data["msg"]}
	}
	return encode(map[string]any{"source": key, "result": result}), len(items) > 0
}
