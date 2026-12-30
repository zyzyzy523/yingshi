// Package httpx validates user supplied addresses and performs upstream
// requests with the same relay and redirect policy as the original host.
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"yingshi/internal/jsonutil"
)

// RelayHeader marks requests made on behalf of the app. Relayed URLs cannot
// read this app's own APIs.
const RelayHeader = "X-YingShi-Relay"

var headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

var restrictedHeaders = map[string]bool{
	"host": true, "connection": true, "content-length": true,
	"range": true, "accept-encoding": true,
}

// ValidURL accepts only absolute HTTP(S) URLs without credentials or control
// characters.
func ValidURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("必须是有效的 HTTP(S) 地址")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.User != nil || strings.ContainsFunc(raw, func(r rune) bool { return r < 32 }) {
		return "", errors.New("必须是有效的 HTTP(S) 地址")
	}
	return raw, nil
}

// QuoteURL percent-encodes the path and query the way urllib does while
// keeping already valid URL punctuation intact.
func QuoteURL(raw string) (string, error) {
	valid, err := ValidURL(raw)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(valid)
	if err != nil {
		return "", errors.New("必须是有效的 HTTP(S) 地址")
	}
	parsed.Fragment = ""
	// Keep encoded delimiters such as %2F inside a single media route parameter.
	parsed.RawPath = escapePath(parsed.EscapedPath())
	parsed.RawQuery = escapeQuery(parsed.RawQuery)
	return parsed.String(), nil
}

func escapePath(path string) string {
	var builder strings.Builder
	for _, r := range path {
		if isPathSafe(r) {
			builder.WriteRune(r)
		} else {
			builder.WriteString(percentEncode(r))
		}
	}
	return builder.String()
}

func escapeQuery(query string) string {
	var builder strings.Builder
	for _, r := range query {
		if isQuerySafe(r) {
			builder.WriteRune(r)
		} else {
			builder.WriteString(percentEncode(r))
		}
	}
	return builder.String()
}

func isPathSafe(r rune) bool {
	const safe = "/%:@!$&'()*+,;=-._~"
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(safe, r)
}

func isQuerySafe(r rune) bool {
	const safe = "=&%:@!$'()*+,;/?-._~[]"
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(safe, r)
}

func percentEncode(r rune) string {
	raw := []byte(string(r))
	var builder strings.Builder
	for _, b := range raw {
		builder.WriteString(fmt.Sprintf("%%%02X", b))
	}
	return builder.String()
}

// CleanHeaders validates a header map coming from configuration or a source.
func CleanHeaders(value any) (map[string]string, error) {
	object, err := coerceHeaders(value)
	if err != nil {
		return nil, err
	}
	clean := map[string]string{}
	for key, raw := range object {
		content := raw
		if !headerName.MatchString(key) || strings.ContainsAny(content, "\r\n") || restrictedHeaders[strings.ToLower(key)] {
			continue
		}
		clean[key] = content
	}
	return clean, nil
}

func coerceHeaders(value any) (map[string]string, error) {
	switch typed := value.(type) {
	case nil:
		return map[string]string{}, nil
	case map[string]string:
		return typed, nil
	case map[string]any:
		result := make(map[string]string, len(typed))
		for key, item := range typed {
			result[key] = textOf(item)
		}
		return result, nil
	case string:
		if strings.TrimSpace(typed) == "" {
			return map[string]string{}, nil
		}
		decoded, err := jsonutil.DecodeAny([]byte(typed))
		if err != nil {
			return nil, errors.New("请求头必须是 JSON 对象")
		}
		return coerceHeaders(decoded)
	default:
		return nil, errors.New("请求头必须是 JSON 对象")
	}
}

func textOf(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case json.Number:
		return typed.String()
	case float64:
		return trimNumber(typed)
	default:
		encoded, err := jsonutil.Marshal(value)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

// Client is the upstream HTTP client. Redirects are validated and sensitive
// headers are dropped when the origin changes.
type Client struct {
	http   *http.Client
	stream *http.Client
}

// NewClient builds a client with a 25 second timeout.
func NewClient() *Client {
	client := &http.Client{
		Timeout: 25 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if _, err := ValidURL(req.URL.String()); err != nil {
				return err
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			previous := via[len(via)-1].URL
			if previous.Scheme != req.URL.Scheme || previous.Host != req.URL.Host {
				for key := range req.Header {
					switch strings.ToLower(key) {
					case "user-agent", "accept", "range", "accept-encoding":
					default:
						req.Header.Del(key)
					}
				}
			}
			req.Header.Set(RelayHeader, "1")
			return nil
		},
	}
	// The normal REST timeout also limits body reads. A playing movie or a
	// download may legitimately stream for hours. Bound connection setup and
	// response headers, and let the downstream request cancel the body.
	stream := *client
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 25 * time.Second
	transport.MaxIdleConnsPerHost = 12
	stream.Transport = transport
	stream.Timeout = 0
	return &Client{http: client, stream: &stream}
}

// Shared is the process-wide upstream client.
var Shared = NewClient()

// Upstream performs a GET request with prepared headers.
func (c *Client) Upstream(rawURL string, headers map[string]string) (*http.Response, error) {
	return upstream(context.Background(), c.http, rawURL, headers)
}

func Stream(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	return upstream(ctx, Shared.stream, rawURL, headers)
}

func upstream(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (*http.Response, error) {
	quoted, err := QuoteURL(rawURL)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, quoted, nil)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	request.Header.Set(RelayHeader, "1")
	return client.Do(request)
}

// Upstream is the package-level convenience wrapper.
func Upstream(rawURL string, headers map[string]string) (*http.Response, error) {
	return Shared.Upstream(rawURL, headers)
}

// Do performs an arbitrary request (used by the drpy HTTP bridge).
func (c *Client) Do(method, rawURL string, headers map[string]string, body []byte, timeout time.Duration) (*http.Response, error) {
	quoted, err := QuoteURL(rawURL)
	if err != nil {
		return nil, err
	}
	if method == "" {
		method = http.MethodGet
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(strings.ToUpper(method), quoted, reader)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	request.Header.Set(RelayHeader, "1")
	client := *c.http
	if timeout > 0 {
		client.Timeout = timeout
	}
	return client.Do(request)
}

// Do is the package-level convenience wrapper.
func Do(method, rawURL string, headers map[string]string, body []byte, timeout time.Duration) (*http.Response, error) {
	return Shared.Do(method, rawURL, headers, body, timeout)
}

// ReadRemote fetches at most limit bytes and returns the body with the final
// address after redirects.
func ReadRemote(rawURL string, limit int64, headers map[string]string) ([]byte, string, error) {
	return ReadRemoteContext(context.Background(), rawURL, limit, headers)
}

// ReadRemoteContext also cancels the body read when the caller disconnects.
func ReadRemoteContext(ctx context.Context, rawURL string, limit int64, headers map[string]string) ([]byte, string, error) {
	response, err := upstream(ctx, Shared.http, rawURL, headers)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > limit {
		return nil, "", errors.New("远程文件超过大小限制")
	}
	return raw, response.Request.URL.String(), nil
}

// StatusError carries an upstream HTTP status.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string { return "上游返回 HTTP " + intText(e.Code) }

func intText(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [20]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		digits[index] = '-'
	}
	return string(digits[index:])
}

func trimNumber(value float64) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "0"
	}
	return string(encoded)
}
