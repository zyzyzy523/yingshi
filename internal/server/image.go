package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"yingshi/internal/apppaths"
	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/media"
	"yingshi/internal/source"
)

const (
	imageMemoryEntries = 128
	imageMemoryBytes   = 32 * 1024 * 1024
	imageDiskBytes     = 256 * 1024 * 1024
	imageDiskTarget    = 192 * 1024 * 1024
)

func firstValue(values url.Values, key string) string {
	if items, ok := values[key]; ok && len(items) > 0 {
		return items[0]
	}
	return ""
}

func imageCacheDir() string { return filepath.Join(apppaths.WorkDir(), "images") }

func (app *App) image(writer http.ResponseWriter, request *http.Request) {
	values, _ := url.ParseQuery(request.URL.RawQuery)
	value := firstValue(values, "url")
	sourceKey := firstValue(values, "source")
	cfg, err := app.config()
	if err != nil {
		app.errorResponse(writer, false, err, http.StatusBadGateway)
		return
	}
	sourceConfig := findSource(cfg, sourceKey)
	if sourceConfig == nil {
		sourceConfig = map[string]any{}
	}
	identity, _ := jsonutil.Marshal([]any{value, sourceConfig})
	sum := sha256.Sum256(identity)
	cacheKey := hex.EncodeToString(sum[:])
	raw, mimeType := app.cachedImage(cacheKey)
	if raw == nil {
		raw, mimeType, err = app.loadImage(cacheKey, sourceConfig, value)
		if err != nil {
			app.errorResponse(writer, false, err, http.StatusBadGateway)
			return
		}
	}
	sendData(writer, raw, mimeType, http.StatusOK, "no-store")
}

// cachedImage serves a cover from the memory or disk cache.
func (app *App) cachedImage(key string) ([]byte, string) {
	app.imageMu.Lock()
	entry, ok := app.imageCache[key]
	app.imageMu.Unlock()
	if ok && entry.until.After(time.Now()) {
		return entry.raw, entry.mime
	}
	raw, err := os.ReadFile(filepath.Join(imageCacheDir(), key))
	if err != nil || len(raw) == 0 {
		return nil, ""
	}
	mimeType, err := media.ImageMIME(raw)
	if err != nil {
		_ = os.Remove(filepath.Join(imageCacheDir(), key))
		return nil, ""
	}
	app.cacheImageMemory(key, raw, mimeType)
	return raw, mimeType
}

// loadImage fetches one cover, deduplicating concurrent requests for it.
func (app *App) loadImage(key string, sourceConfig map[string]any, value string) ([]byte, string, error) {
	app.imageMu.Lock()
	if flight, ok := app.imageFlight[key]; ok {
		app.imageMu.Unlock()
		<-flight.done
		return flight.raw, flight.mime, flight.err
	}
	flight := &imageFlight{done: make(chan struct{})}
	app.imageFlight[key] = flight
	app.imageMu.Unlock()
	flight.raw, flight.mime, flight.err = app.fetchImage(sourceConfig, value)
	app.imageMu.Lock()
	delete(app.imageFlight, key)
	app.imageMu.Unlock()
	close(flight.done)
	if flight.err == nil {
		app.storeImage(key, flight.raw, flight.mime)
	}
	return flight.raw, flight.mime, flight.err
}

func (app *App) fetchImage(sourceConfig map[string]any, value string) ([]byte, string, error) {
	base := text(sourceConfig["api"])
	if base == "" {
		base = text(sourceConfig["path"])
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = ""
	}
	address, imageHeaders := media.ImageAddress(value, base)
	valid, err := httpx.ValidURL(address)
	if err != nil {
		return nil, "", err
	}
	parsed, _ := url.Parse(valid)
	var raw []byte
	if isLoopbackHost(parsed.Hostname()) && parsed.Path == "/proxy" && len(sourceConfig) > 0 {
		params := map[string]any{}
		query, _ := url.ParseQuery(parsed.RawQuery)
		for key, items := range query {
			if len(items) > 0 {
				params[key] = items[0]
			}
		}
		result, err := source.Query(app.Sources, sourceConfig, "proxy", params)
		if err != nil {
			return nil, "", err
		}
		items, ok := result.([]any)
		if !ok || len(items) < 3 {
			return nil, "", errors.New("站源封面代理未返回图片")
		}
		if status, ok := integerValue(items[0]); !ok || status != 200 {
			return nil, "", errors.New("站源封面代理未返回图片")
		}
		switch body := items[2].(type) {
		case []byte:
			raw = body
		case string:
			raw = []byte(body)
		default:
			return nil, "", errors.New("站源封面代理未返回图片数据")
		}
	} else {
		headers := map[string]string{
			"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/134.0.0.0 Safari/537.36",
			"Accept":     "image/avif,image/webp,image/*;q=0.9,*/*;q=0.1",
		}
		for name, content := range mustHeaders(sourceConfig["image_headers"]) {
			headers[name] = content
		}
		for name, content := range imageHeaders {
			headers[name] = content
		}
		response, err := httpx.Upstream(valid, headers)
		if err != nil {
			return nil, "", err
		}
		if response.StatusCode == http.StatusForbidden {
			_, hasReferer := headerValue(headers, "Referer")
			if !hasReferer {
				response.Body.Close()
				if strings.HasSuffix(strings.ToLower(parsed.Hostname()), "hdslb.com") {
					headers["Referer"] = "https://www.bilibili.com/"
				} else {
					headers["Referer"] = parsed.Scheme + "://" + parsed.Host + "/"
				}
				response, err = httpx.Upstream(valid, headers)
				if err != nil {
					return nil, "", err
				}
			}
		}
		if response.StatusCode >= 400 {
			code := response.StatusCode
			response.Body.Close()
			return nil, "", errors.New("上游媒体 HTTP " + itoa(code))
		}
		raw, err = io.ReadAll(io.LimitReader(response.Body, 8*1024*1024+1))
		response.Body.Close()
		if err != nil {
			return nil, "", err
		}
	}
	if len(raw) > 8*1024*1024 {
		return nil, "", errors.New("封面图片过大")
	}
	mimeType, err := media.ImageMIME(raw)
	if err != nil {
		return nil, "", err
	}
	return raw, mimeType, nil
}

// storeImage keeps a fetched cover in memory and on disk.
func (app *App) storeImage(key string, raw []byte, mimeType string) {
	app.cacheImageMemory(key, raw, mimeType)
	directory := imageCacheDir()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(directory, key), raw, 0o644)
	app.imageMu.Lock()
	writes := app.imageWrites
	app.imageMu.Unlock()
	if writes%64 == 0 {
		trimImageDisk(directory)
	}
}

func (app *App) cacheImageMemory(key string, raw []byte, mimeType string) {
	app.imageMu.Lock()
	defer app.imageMu.Unlock()
	now := time.Now()
	for name, entry := range app.imageCache {
		if entry.until.Before(now) {
			delete(app.imageCache, name)
		}
	}
	total := 0
	for _, entry := range app.imageCache {
		total += len(entry.raw)
	}
	for len(app.imageCache) > 0 && (len(app.imageCache) >= imageMemoryEntries || total+len(raw) > imageMemoryBytes) {
		for name, entry := range app.imageCache {
			total -= len(entry.raw)
			delete(app.imageCache, name)
			break
		}
	}
	app.imageCache[key] = imageEntry{until: now.Add(30 * time.Minute), raw: raw, mime: mimeType}
	app.imageWrites++
}

// trimImageDisk keeps the cover cache bounded, dropping the oldest files.
func trimImageDisk(directory string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	type cachedFile struct {
		path string
		size int64
		mod  time.Time
	}
	files := make([]cachedFile, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, cachedFile{filepath.Join(directory, entry.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= imageDiskBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, item := range files {
		if total <= imageDiskTarget {
			break
		}
		if err := os.Remove(item.path); err == nil {
			total -= item.size
		}
	}
}

func mustHeaders(value any) map[string]string {
	headers, err := httpx.CleanHeaders(value)
	if err != nil {
		return map[string]string{}
	}
	return headers
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

func integerValue(value any) (int, bool) {
	switch typed := value.(type) {
	case jsonNumber:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case float64:
		if typed != float64(int(typed)) {
			return 0, false
		}
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	}
	return 0, false
}

func headerValue(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func itoa(value int) string { return strconv.Itoa(value) }
