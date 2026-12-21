// Package playback turns source results into playable local media routes.
package playback

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/sysproc"
)

// Error is a known playback failure with a stable code.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func playbackError(code, message string) error { return &Error{Code: code, Message: message} }

// Entry is one registered media address.
type Entry struct {
	URL         string
	Headers     map[string]string
	Origin      string
	Until       time.Time
	Transform   map[string]any
	ProxySource string
	Codecs      map[string]any
	Info        map[string]any
}

// Registry maps opaque media keys to upstream addresses.
type Registry struct {
	mu        sync.Mutex
	token     string
	entries   map[string]*Entry
	nextSweep time.Time
	port      int
}

// NewRegistry creates an empty registry for a server port.
func NewRegistry(port int) *Registry {
	buffer := make([]byte, 32)
	_, _ = rand.Read(buffer)
	return &Registry{token: base64.RawURLEncoding.EncodeToString(buffer), entries: map[string]*Entry{}, port: port}
}

// SetPort updates the loopback port used for internal probes.
func (registry *Registry) SetPort(port int) {
	registry.mu.Lock()
	registry.port = port
	registry.mu.Unlock()
}

// Port returns the loopback server port.
func (registry *Registry) Port() int {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.port
}

var knownSuffixes = map[string]bool{
	".m3u8": true, ".mpd": true, ".ts": true, ".mp4": true, ".m4s": true,
	".aac": true, ".key": true, ".vtt": true,
}

// Register stores an address and returns its local /media path.
func (registry *Registry) Register(address string, headers map[string]string, origin, extension string, transform map[string]any, proxySource string) (string, error) {
	if _, err := httpx.ValidURL(address); err != nil {
		return "", err
	}
	if headers == nil {
		headers = map[string]string{}
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return "", errors.New("必须是有效的 HTTP(S) 地址")
	}
	if origin == "" {
		origin = parsed.Scheme + "://" + parsed.Host
	}
	suffix := strings.ToLower(path.Ext(parsed.Path))
	if !knownSuffixes[suffix] {
		suffix = extension
		if suffix == "" {
			suffix = ".bin"
		}
	}
	identityParts := []any{address, headers, origin, transform, proxySource}
	identity, err := json.Marshal(identityParts)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(registry.token), identity...))
	key := hex.EncodeToString(sum[:])[:40] + suffix
	registry.mu.Lock()
	defer registry.mu.Unlock()
	now := time.Now()
	// Register runs once per segment. Scanning every previous segment on every
	// insert makes a long playlist quadratic and blocks the decoder's first GET.
	if !now.Before(registry.nextSweep) || len(registry.entries) >= 20000 {
		for existing, entry := range registry.entries {
			if entry.Until.Before(now) {
				delete(registry.entries, existing)
			}
		}
		registry.nextSweep = now.Add(time.Minute)
	}
	if len(registry.entries) >= 20000 && registry.entries[key] == nil {
		return "", errors.New("媒体缓存已满，请稍后重试")
	}
	registry.entries[key] = &Entry{
		URL: address, Headers: headers, Origin: origin, Until: now.Add(6 * time.Hour),
		Transform: transform, ProxySource: proxySource,
	}
	return "/media/" + key, nil
}

// Get returns a live entry.
func (registry *Registry) Get(key string) *Entry {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry, ok := registry.entries[key]
	if !ok || entry.Until.Before(time.Now()) {
		return nil
	}
	return entry
}

// Remove drops one entry.
func (registry *Registry) Remove(key string) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	delete(registry.entries, key)
}

func (registry *Registry) internalAddress(key string) string {
	return "http://127.0.0.1:" + strconv.Itoa(registry.Port()) + "/media/" + key
}

// MediaCodecs probes the streams of a registered media address once.
func (registry *Registry) MediaCodecs(key string) (map[string]any, error) {
	entry := registry.Get(key)
	if entry == nil {
		return nil, errors.New("媒体地址过期，请重新解析")
	}
	registry.mu.Lock()
	if entry.Codecs != nil {
		codecs := entry.Codecs
		registry.mu.Unlock()
		return codecs, nil
	}
	registry.mu.Unlock()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		// Without ffprobe the format is unknown; the system player may still
		// decode the stream, so report empty capabilities instead of failing.
		codecs := map[string]any{"format": "", "video": []any{}, "duration": 0.0}
		registry.mu.Lock()
		entry.Codecs = codecs
		registry.mu.Unlock()
		return codecs, nil
	}
	output, err := runCommand(35*time.Second, "ffprobe", "-v", "error", "-rw_timeout", "15000000",
		"-analyzeduration", "2000000", "-probesize", "2000000", "-show_entries",
		"format=format_name,duration:stream=codec_type,codec_name,profile,width,height,pix_fmt,color_transfer:stream_disposition=attached_pic",
		"-of", "json", registry.internalAddress(key))
	if err != nil {
		return nil, errors.New("无法检查原画格式，请切换兼容播放或重新解析")
	}
	data, err := jsonutil.DecodeObject(output)
	if err != nil {
		return nil, errors.New("无法检查原画格式，请切换兼容播放或重新解析")
	}
	streams := []any{}
	if items, ok := data["streams"].([]any); ok {
		for _, item := range items {
			stream, ok := item.(map[string]any)
			if !ok || text(stream["codec_type"]) != "video" || jsonutil.Int(stream["width"], 0) <= 0 {
				continue
			}
			if disposition, ok := stream["disposition"].(map[string]any); ok && jsonutil.Int(disposition["attached_pic"], 0) != 0 {
				continue
			}
			streams = append(streams, stream)
		}
	}
	format := ""
	duration := 0.0
	if formatInfo, ok := data["format"].(map[string]any); ok {
		format = text(formatInfo["format_name"])
		switch value := formatInfo["duration"].(type) {
		case json.Number:
			duration, _ = value.Float64()
		case string:
			if value != "" && value != "N/A" {
				fmt.Sscan(value, &duration)
			}
		}
	}
	if math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0 {
		duration = 0
	}
	codecs := map[string]any{"format": format, "video": streams, "duration": duration}
	registry.mu.Lock()
	entry.Codecs = codecs
	if duration > 0 && format != "hls" {
		entry.Info = map[string]any{"duration": duration, "live": false}
	}
	registry.mu.Unlock()
	return codecs, nil
}

func runCommand(timeout time.Duration, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	var buffer bytes.Buffer
	cmd.Stdout = &buffer
	if err := sysproc.Start(cmd); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
		return buffer.Bytes(), nil
	case <-time.After(timeout):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return nil, errors.New("timeout")
	}
}

// MediaInfo reports full-episode duration and whether the stream is live.
func (registry *Registry) MediaInfo(key string) (map[string]any, error) {
	entry := registry.Get(key)
	if entry == nil {
		return nil, errors.New("媒体地址过期，请重新解析")
	}
	registry.mu.Lock()
	if entry.Info != nil {
		info := entry.Info
		registry.mu.Unlock()
		return info, nil
	}
	registry.mu.Unlock()
	address := registry.internalAddress(key)
	for attempt := 0; attempt < 4; attempt++ {
		response, err := httpx.Upstream(address, nil)
		if err != nil {
			return nil, err
		}
		prefix := make([]byte, 4096)
		count, _ := io.ReadFull(response.Body, prefix)
		prefix = prefix[:count]
		if !bytes.HasPrefix(bytes.TrimLeft(prefix, "\xef\xbb\xbf\r\n "), []byte("#EXTM3U")) {
			response.Body.Close()
			break
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024+1))
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		body = append(prefix, body...)
		if len(body) > 8*1024*1024 {
			return nil, errors.New("媒体清单过大")
		}
		playlist := strings.TrimPrefix(string(body), "\uFEFF")
		if strings.Contains(playlist, "#EXT-X-STREAM-INF:") {
			var variant string
			for _, line := range strings.Split(playlist, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
					variant = trimmed
					break
				}
			}
			if variant == "" {
				return nil, errors.New("视频主清单没有可用线路")
			}
			resolved, err := url.Parse(address)
			if err != nil {
				return nil, err
			}
			reference, err := url.Parse(variant)
			if err != nil {
				return nil, err
			}
			address = resolved.ResolveReference(reference).String()
			continue
		}
		live := !strings.Contains(playlist, "#EXT-X-ENDLIST")
		duration := 0.0
		for _, line := range strings.Split(playlist, "\n") {
			if strings.HasPrefix(line, "#EXTINF:") {
				value := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
				if index := strings.IndexByte(value, ','); index >= 0 {
					value = value[:index]
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err == nil {
					duration += parsed
				}
			}
		}
		if live {
			duration = 0
		}
		info := map[string]any{"duration": duration, "live": live}
		registry.mu.Lock()
		entry.Info = info
		registry.mu.Unlock()
		return info, nil
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return map[string]any{"duration": 0.0, "live": false}, nil
	}
	output, err := runCommand(30*time.Second, "ffprobe", "-v", "error", "-rw_timeout", "15000000",
		"-analyzeduration", "1000000", "-probesize", "1000000",
		"-show_entries", "format=duration:stream=duration", "-of", "json", address)
	if err != nil {
		return nil, errors.New("无法读取整集时长，请检查解析后的媒体地址")
	}
	data, err := jsonutil.DecodeObject(output)
	if err != nil {
		return nil, errors.New("无法读取整集时长，请检查解析后的媒体地址")
	}
	values := []any{}
	if format, ok := data["format"].(map[string]any); ok {
		values = append(values, format["duration"])
	}
	if streams, ok := data["streams"].([]any); ok {
		for _, item := range streams {
			if stream, ok := item.(map[string]any); ok {
				values = append(values, stream["duration"])
			}
		}
	}
	duration := 0.0
	for _, value := range values {
		parsed := 0.0
		switch typed := value.(type) {
		case json.Number:
			parsed, _ = typed.Float64()
		case string:
			if typed != "" && typed != "N/A" {
				fmt.Sscan(typed, &parsed)
			}
		}
		if !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed > duration {
			duration = parsed
		}
	}
	info := map[string]any{"duration": duration, "live": false}
	registry.mu.Lock()
	entry.Info = info
	registry.mu.Unlock()
	return info, nil
}

func text(value any) string {
	if value == nil {
		return ""
	}
	return jsonutil.Text(value)
}
