// Package drpy implements the synchronous HTTP bridge used by drpy sources.
package drpy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
)

// Run reads one JSON request from stdin and writes the JSON response. It
// returns the process exit code.
func Run(in io.Reader, out io.Writer) int {
	raw, err := io.ReadAll(io.LimitReader(in, 16*1024*1024))
	if err != nil {
		return fail(out, err)
	}
	request, err := jsonutil.DecodeObject(raw)
	if err != nil {
		return fail(out, err)
	}
	address, err := httpx.ValidURL(jsonutil.Text(request["url"]))
	if err != nil {
		return fail(out, err)
	}
	options := map[string]any{}
	if value, ok := request["options"].(map[string]any); ok {
		options = value
	}
	headers, err := httpx.CleanHeaders(options["headers"])
	if err != nil {
		return fail(out, err)
	}
	method := "GET"
	if value, ok := options["method"].(string); ok && value != "" {
		method = strings.ToUpper(value)
	}
	var body []byte
	if value, ok := options["body"]; ok {
		body = encodeBody(value)
	} else if value, ok := options["data"]; ok {
		body = encodeBody(value)
	}
	timeout := 20 * time.Second
	if value, ok := options["timeout"]; ok {
		if milliseconds, err := strconv.ParseFloat(jsonutil.Text(value), 64); err == nil {
			seconds := milliseconds / 1000
			if seconds < 1 {
				seconds = 1
			}
			if seconds > 60 {
				seconds = 60
			}
			timeout = time.Duration(seconds * float64(time.Second))
		}
	}
	response, err := httpx.Do(method, address, headers, body, timeout)
	if err != nil {
		return fail(out, err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024+1))
	if err != nil {
		return fail(out, err)
	}
	if len(content) > 8*1024*1024 {
		return fail(out, fmt.Errorf("drpy response too large"))
	}
	var rendered any
	if jsonutil.Text(options["buffer"]) == "2" {
		rendered = base64.StdEncoding.EncodeToString(content)
	} else {
		charset := responseCharset(response.Header.Get("Content-Type"))
		rendered = decodeCharset(content, charset)
	}
	replyHeaders := map[string]string{}
	for key, values := range response.Header {
		replyHeaders[key] = strings.Join(values, ", ")
	}
	result := map[string]any{"code": response.StatusCode, "headers": replyHeaders, "content": rendered}
	encoded, err := jsonutil.Marshal(result)
	if err != nil {
		return fail(out, err)
	}
	fmt.Fprintln(out, string(encoded))
	return 0
}

func fail(out io.Writer, err error) int {
	encoded, _ := json.Marshal(map[string]any{"error": err.Error()})
	fmt.Fprintln(out, string(encoded))
	return 1
}

func encodeBody(value any) []byte {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		return []byte(typed)
	case map[string]any:
		values := url.Values{}
		for key, item := range typed {
			values.Set(key, jsonutil.Text(item))
		}
		return []byte(values.Encode())
	default:
		encoded, err := jsonutil.Marshal(value)
		if err != nil {
			return nil
		}
		return encoded
	}
}

func responseCharset(contentType string) string {
	for _, part := range strings.Split(contentType, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "charset=") {
			return strings.Trim(strings.TrimPrefix(part, "charset="), `"`)
		}
	}
	return "utf-8"
}

func decodeCharset(raw []byte, charset string) string {
	switch strings.ToLower(charset) {
	case "", "utf-8", "utf8":
		return string(raw)
	case "latin-1", "iso-8859-1", "ascii":
		runes := make([]rune, len(raw))
		for index, value := range raw {
			runes[index] = rune(value)
		}
		return string(runes)
	default:
		// Unsupported legacy encodings keep their bytes visible instead of
		// silently dropping content.
		return string(raw)
	}
}
