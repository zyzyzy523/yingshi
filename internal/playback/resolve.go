package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/source"
	"yingshi/internal/tvbox"
)

// Response is the common shape of upstream and source-proxy media responses.
type Response interface {
	io.ReadCloser
	Header() http.Header
	StatusCode() int
	FinalURL() string
}

type upstreamResponse struct {
	*http.Response
	release func()
}

func (response upstreamResponse) Header() http.Header        { return response.Response.Header }
func (response upstreamResponse) StatusCode() int            { return response.Response.StatusCode }
func (response upstreamResponse) FinalURL() string           { return response.Response.Request.URL.String() }
func (response upstreamResponse) Read(p []byte) (int, error) { return response.Response.Body.Read(p) }
func (response upstreamResponse) Close() error {
	err := response.Response.Body.Close()
	if response.release != nil {
		response.release()
	}
	return err
}

// ProxyResponse is a complete body returned by a source's local proxy.
type ProxyResponse struct {
	*bytes.Reader
	URL         string
	Status      int
	ContentType string
	Size        int
}

func (response *ProxyResponse) Close() error { return nil }

func (response *ProxyResponse) Header() http.Header {
	header := http.Header{}
	if response.ContentType != "" {
		header.Set("Content-Type", response.ContentType)
	}
	header.Set("Content-Length", strconv.Itoa(response.Size))
	return header
}

func (response *ProxyResponse) StatusCode() int  { return response.Status }
func (response *ProxyResponse) FinalURL() string { return response.URL }

// UpstreamError is an HTTP status returned by an upstream media server.
type UpstreamError struct{ Code int }

func (e *UpstreamError) Error() string { return "上游返回 HTTP " + strconv.Itoa(e.Code) }

// OpenMedia holds the source while its loopback stream is in use. TVBox
// callbacks return their whole response in one call and can release earlier.
func OpenMedia(ctx context.Context, manager *source.Manager, entry *Entry, headers map[string]string) (Response, error) {
	var params map[string]string
	if entry.ProxySource != "" {
		params = tvbox.ProxyParams(entry.URL)
	}
	if params == nil {
		var release func()
		if entry.ProxySource != "" && IsCatPawMedia(entry.URL) {
			_, done, ok := manager.CheckoutKey(entry.ProxySource)
			if !ok {
				return nil, playbackError("source_proxy_expired", "站源已更新，请重新选集。")
			}
			release = sync.OnceFunc(done)
		}
		response, err := httpx.Stream(ctx, entry.URL, headers)
		if err != nil {
			if release != nil {
				release()
			}
			return nil, err
		}
		return upstreamResponse{response, release}, nil
	}
	plugin, release, ok := manager.CheckoutKey(entry.ProxySource)
	if !ok {
		return nil, playbackError("source_proxy_expired", "站源已更新，请重新选集。")
	}
	defer release()
	proxyParams := map[string]any{}
	for key, value := range params {
		proxyParams[key] = value
	}
	var result any
	var err error
	if cancelable, ok := plugin.(source.Cancelable); ok {
		result, err = cancelable.CallContext(ctx, "proxy", proxyParams)
	} else {
		result, err = plugin.Call("proxy", proxyParams)
	}
	if err != nil {
		return nil, playbackError("source_proxy_callback", "站源的 TVBox 本机代理未能取得视频，请重新选集或更换线路。")
	}
	items, ok := result.([]any)
	if !ok || len(items) < 3 {
		return nil, playbackError("source_proxy_response", "站源的 TVBox 本机代理未返回有效视频数据。")
	}
	status, ok := integer(items[0])
	if !ok || status < 200 || status > 599 || status == 204 || status == 205 || status == 206 {
		return nil, playbackError("source_proxy_response", "站源的 TVBox 本机代理返回了无效状态。")
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{Code: status}
	}
	var body []byte
	switch typed := items[2].(type) {
	case []byte:
		body = typed
	case string:
		body = []byte(typed)
	default:
		return nil, playbackError("source_proxy_response", "站源的 TVBox 本机代理未返回有效视频数据。")
	}
	if len(body) > 64*1024*1024 {
		return nil, playbackError("source_proxy_response", "站源的 TVBox 本机代理未返回有效视频数据。")
	}
	mime := ""
	if value, ok := items[1].(string); ok && value != "" && !strings.ContainsAny(value, "\r\n") {
		mime = value
	}
	return &ProxyResponse{Reader: bytes.NewReader(body), URL: entry.URL, Status: status, ContentType: mime, Size: len(body)}, nil
}

func integer(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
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

func registerMedia(registry *Registry, address string, headers map[string]string, origin, extension string, transform map[string]any, proxySource string) (string, error) {
	if _, err := httpx.ValidURL(address); err != nil {
		return "", err
	}
	copied := map[string]string{}
	for key, value := range headers {
		copied[key] = value
	}
	parsed, _ := url.Parse(address)
	hostname := strings.ToLower(parsed.Hostname())
	for _, domain := range []string{"bilivideo.com", "bilivideo.cn", "bilivideo.net"} {
		if hostname == domain || strings.HasSuffix(hostname, "."+domain) {
			names := map[string]bool{}
			for name := range copied {
				names[strings.ToLower(name)] = true
			}
			if !names["referer"] {
				copied["Referer"] = "https://www.bilibili.com/"
			}
			if !names["user-agent"] {
				copied["User-Agent"] = "Mozilla/5.0"
			}
			break
		}
	}
	clean, err := httpx.CleanHeaders(copied)
	if err != nil {
		return "", err
	}
	if origin == "" {
		origin = parsed.Scheme + "://" + parsed.Host
	}
	return registry.Register(address, clean, origin, extension, transform, proxySource)
}

// RegisterMedia validates an address and returns its local /media route.
func RegisterMedia(registry *Registry, address string, headers map[string]string, origin, extension string, transform map[string]any, proxySource string) (string, error) {
	return registerMedia(registry, address, headers, origin, extension, transform, proxySource)
}

// Match the private listener created by js_runtime/proxy.mjs.
var catPawMedia = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/catpaw/[a-f0-9]{32}/(proxy|media)/`)

func IsCatPawMedia(address string) bool { return catPawMedia.MatchString(address) }

// SourceMedia registers a playback address and associates local proxies with their source.
func SourceMedia(registry *Registry, sourceConfig map[string]any, address string, headers map[string]string, mediaFormat string) (string, error) {
	valid, err := httpx.ValidURL(tvbox.HTTPURL(address))
	if err != nil {
		return "", err
	}
	clean, err := httpx.CleanHeaders(headers)
	if err != nil {
		return "", err
	}
	params := tvbox.ProxyParams(valid)
	if params == nil {
		owner := ""
		if text(sourceConfig["type"]) == "js" && IsCatPawMedia(valid) {
			owner = source.Key(sourceConfig)
		}
		return registerMedia(registry, valid, clean, "", "", nil, owner)
	}
	ownerType := tvbox.ProxySourceType(params)
	if ownerType != "" && ownerType == text(sourceConfig["type"]) {
		extension := tvbox.MediaExtension(params, mediaFormat)
		return registerMedia(registry, valid, clean, "", extension, nil, source.Key(sourceConfig))
	}
	if action := params["do"]; action == "youku4k" || action == "iqiyi4k" {
		remote, transform, err := tvbox.Unpack(valid)
		if err != nil {
			return "", playbackError("source_proxy_ticket", err.Error())
		}
		if remote == "" {
			return "", playbackError("source_proxy_unsupported", "这条线路使用了当前应用不支持的 TVBox 本机代理，请更换线路或解析接口。")
		}
		extra := map[string]string{}
		for key, value := range clean {
			extra[key] = value
		}
		if _, ok := headerValue(extra, "User-Agent"); !ok {
			extra["User-Agent"] = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
		}
		if _, ok := headerValue(extra, "Referer"); !ok {
			if transform["kind"] == "youku4k" {
				extra["Referer"] = "https://v.youku.com/"
			} else {
				extra["Referer"] = "https://www.iqiyi.com/"
			}
		}
		remoteValid, err := httpx.ValidURL(remote)
		if err != nil {
			return "", err
		}
		if tvbox.ProxyParams(remoteValid) == nil {
			return registerMedia(registry, remoteValid, extra, "", ".m3u8", transform, "")
		}
	}
	return "", playbackError("source_proxy_unsupported", "这条线路使用了当前应用不支持的 TVBox 本机代理，请更换线路或解析接口。")
}

func headerValue(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func parserURL(parser map[string]any, value string) string {
	encoded := strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
	address := text(parser["url"])
	if strings.Contains(address, "{url}") {
		return strings.ReplaceAll(address, "{url}", encoded)
	}
	if strings.HasSuffix(address, "=") {
		return address + encoded
	}
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	return address + separator + "url=" + encoded
}

func readParser(target string, headers map[string]string) ([]byte, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		response, err := httpx.Upstream(target, headers)
		if err != nil {
			if attempt == 0 {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			var netError net.Error
			timeout := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netError) && netError.Timeout())
			if timeout {
				return nil, "", playbackError("parser_timeout", "解析服务响应超时，请稍后重试。")
			}
			return nil, "", playbackError("parser_connection", "电脑暂时无法连接解析服务，请稍后重试或更换解析接口。")
		}
		if response.StatusCode >= 400 {
			code := response.StatusCode
			response.Body.Close()
			if attempt == 0 && (code == 408 || code == 500 || code == 502 || code == 503 || code == 504) {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			return nil, "", playbackError("parser_http", "解析服务返回 HTTP "+strconv.Itoa(code)+"，请稍后重新选集或更换解析接口。")
		}
		raw, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024+1))
		final := response.Request.URL.String()
		response.Body.Close()
		if err != nil {
			if attempt == 0 {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			return nil, "", playbackError("parser_connection", "电脑暂时无法连接解析服务，请稍后重试或更换解析接口。")
		}
		if len(raw) > 8*1024*1024 {
			return nil, "", errors.New("远程文件超过大小限制")
		}
		return raw, final, nil
	}
	return nil, "", playbackError("parser_connection", "电脑暂时无法连接解析服务，请稍后重试或更换解析接口。")
}

// ResolvePlayback applies the configured parser policy to a source result.
func ResolvePlayback(registry *Registry, sourceConfig map[string]any, result any, cfg map[string]any) (map[string]any, error) {
	object, ok := result.(map[string]any)
	if !ok {
		return nil, errors.New("站源播放结果应为对象")
	}
	selected := text(sourceConfig["parser"])
	if selected == "" {
		selected = text(cfg["default_parser"])
	}
	var parser map[string]any
	if parsers, ok := cfg["parsers"].([]any); ok {
		for _, item := range parsers {
			candidate, ok := item.(map[string]any)
			if ok && text(candidate["key"]) == selected {
				parser = candidate
				break
			}
		}
	}
	value := text(object["url"])
	fallback := value == ""
	if fallback && selected != "none" && parser != nil && text(object["_fallback_url"]) != "" {
		value = text(object["_fallback_url"])
	}
	if value == "" {
		return nil, playbackError("source_no_url", "站源未返回播放地址，请重新选集或更换线路。")
	}
	value = strings.TrimSpace(value)
	if len(value) > 32768 || strings.ContainsFunc(value, func(r rune) bool { return r < 32 }) {
		return nil, errors.New("播放地址格式无效")
	}
	if tvbox.ProxyParams(value) != nil || (text(sourceConfig["type"]) == "js" && IsCatPawMedia(value)) {
		address, err := SourceMedia(registry, sourceConfig, value, headerMap(object["header"]), text(object["format"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": address, "msg": text(object["msg"])}, nil
	}
	requested := fallback ||
		!inList(strings.ToLower(text(textDefault(object["parse"], "0"))), "0", "false", "", "none") ||
		inList(strings.ToLower(text(textDefault(object["jx"], "0"))), "1", "true")
	parseMode := text(sourceConfig["parse_mode"])
	useParser := selected != "none" && (requested || parseMode == "always")
	if !useParser {
		if requested {
			return nil, errors.New("该线路需要解析，请在源管理中选择解析接口")
		}
		address, err := SourceMedia(registry, sourceConfig, value, headerMap(object["header"]), "")
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": address, "msg": text(object["msg"])}, nil
	}
	if parser == nil {
		return nil, errors.New("请先在源管理的「解析接口」中添加接口，并设置默认接口或为此源单独选择")
	}
	if text(parser["type"]) == "unsupported" {
		return nil, errors.New("此 TVBox 扩展解析暂不能执行，请在源管理中选择网页或 JSON 解析")
	}
	target := parserURL(parser, value)
	if text(parser["type"]) == "web" {
		valid, err := httpx.ValidURL(target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"embed": valid, "parser": text(parser["name"]), "msg": "网页解析播放"}, nil
	}
	headers, err := httpx.CleanHeaders(parser["headers"])
	if err != nil {
		return nil, err
	}
	raw, final, err := readParser(target, headers)
	if err != nil {
		return nil, err
	}
	payload, err := jsonutil.DecodeAny(raw)
	if err != nil {
		return nil, playbackError("parser_format", "解析接口未返回 JSON；如果它是播放器网页，请在电脑端将接口类型改为网页解析。")
	}
	data := payload
	if object, ok := payload.(map[string]any); ok {
		if inner, ok := object["data"]; ok {
			switch inner.(type) {
			case map[string]any, string:
				data = inner
			}
		}
	}
	var mediaURL any
	var mediaHeaders any
	switch typed := data.(type) {
	case map[string]any:
		mediaURL = firstTruthy(typed["url"], typed["play_url"], typed["playUrl"])
		mediaHeaders = firstTruthy(typed["header"], typed["headers"])
	case string:
		mediaURL = typed
	}
	if isEmptyHeaders(mediaHeaders) {
		if object, ok := payload.(map[string]any); ok {
			mediaHeaders = firstTruthy(object["header"], object["headers"])
		}
	}
	address, ok := mediaURL.(string)
	if !ok || strings.TrimSpace(address) == "" {
		return nil, playbackError("parser_no_url", "解析接口未返回有效媒体地址（url / data.url），请重新选集或更换解析接口。")
	}
	joined := joinURL(final, strings.TrimSpace(address))
	registered, err := SourceMedia(registry, sourceConfig, joined, headerMap(mediaHeaders), "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"url": registered, "parser": text(parser["name"])}, nil
}

func isEmptyHeaders(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case map[string]any:
		return len(typed) == 0
	case map[string]string:
		return len(typed) == 0
	case string:
		return typed == ""
	}
	return false
}

func headerMap(value any) map[string]string {
	switch typed := value.(type) {
	case map[string]string:
		return typed
	case map[string]any:
		result := map[string]string{}
		for key, item := range typed {
			result[key] = text(item)
		}
		return result
	case string:
		decoded, err := jsonutil.DecodeAny([]byte(typed))
		if err == nil {
			return headerMap(decoded)
		}
	}
	return nil
}

func joinURL(base, reference string) string {
	baseURL, err := url.Parse(base)
	if err != nil {
		return reference
	}
	refURL, err := url.Parse(reference)
	if err != nil {
		return reference
	}
	return baseURL.ResolveReference(refURL).String()
}

func firstTruthy(values ...any) any {
	for _, value := range values {
		switch typed := value.(type) {
		case nil:
			continue
		case string:
			if typed != "" {
				return typed
			}
		case map[string]any:
			if len(typed) > 0 {
				return typed
			}
		default:
			return value
		}
	}
	return nil
}

func inList(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

func textDefault(value any, fallback string) any {
	if value == nil {
		return fallback
	}
	return value
}

// DecodeSegment decrypts a media body for youku/iqiyi TVBox transforms.
func DecodeSegment(raw []byte, transform map[string]any) ([]byte, error) {
	return tvbox.DecodeSegment(raw, transform)
}
