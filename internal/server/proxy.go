package server

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"yingshi/internal/httpx"
	"yingshi/internal/media"
	"yingshi/internal/playback"
	"yingshi/internal/tvbox"
)

var (
	rangePattern      = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)
	startRangePattern = regexp.MustCompile(`^bytes=(\d+)-(\d*)$`)
	contentRange      = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)
	uriPattern        = regexp.MustCompile(`URI="([^"]+)"`)
)

func cleanHeaders(value any) (map[string]string, error) {
	return httpx.CleanHeaders(value)
}

func (app *App) mediaAddress(address string, headers map[string]string, origin, extension string, transform map[string]any, proxySource string) (string, error) {
	return playback.RegisterMedia(app.Registry, address, headers, origin, extension, transform, proxySource)
}

func startsWithM3U8(raw []byte) bool {
	return strings.HasPrefix(strings.TrimLeft(string(raw), "\xef\xbb\xbf\r\n "), "#EXTM3U")
}

func sameOrigin(parsed *url.URL, origin string) bool {
	base, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return parsed.Scheme == base.Scheme && parsed.Host == base.Host
}

func filterHeaders(headers map[string]string, allowed map[string]bool) map[string]string {
	filtered := map[string]string{}
	for key, value := range headers {
		if allowed[strings.ToLower(key)] {
			filtered[key] = value
		}
	}
	return filtered
}

func copyMap(value map[string]any) map[string]any {
	copied := map[string]any{}
	for key, item := range value {
		copied[key] = item
	}
	return copied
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

func lastPathSegment(value string) string {
	if index := strings.LastIndexByte(value, '/'); index >= 0 {
		return value[index+1:]
	}
	return value
}

func (app *App) proxy(writer http.ResponseWriter, request *http.Request, key string) {
	entry := app.Registry.Get(key)
	if entry == nil {
		writeJSON(writer, map[string]any{"error": "媒体地址过期，请重新解析"}, http.StatusGone)
		return
	}
	transform := entry.Transform
	if transform != nil {
		if _, ok := transform["encrypted"]; ok {
			app.encryptedProxy(writer, request, key, entry, transform)
			return
		}
	}
	host := ""
	if parsed, err := url.Parse(entry.URL); err == nil {
		host = strings.ToLower(parsed.Hostname())
	}
	if strings.HasPrefix(host, "dl-") && strings.HasSuffix(host, ".drive.quark.cn") && transform == nil {
		if app.quarkStream(writer, request, entry) {
			return
		}
	}
	headers := map[string]string{}
	for name, value := range entry.Headers {
		headers[name] = value
	}
	headers["Accept-Encoding"] = "identity"
	if value := request.Header.Get("Range"); value != "" {
		headers["Range"] = value
		if validator := request.Header.Get("If-Range"); validator != "" {
			headers["If-Range"] = validator
		}
	}
	response, err := app.openPlaybackMedia(request, entry, headers)
	if err != nil {
		app.proxyError(writer, entry, err)
		return
	}
	first := make([]byte, 4096)
	count, readErr := io.ReadFull(response, first)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		response.Close()
		app.errorResponse(writer, false, readErr, http.StatusBadGateway)
		return
	}
	first = first[:count]
	final := response.FinalURL()
	dash := media.IsDASH(first)
	manifest := dash || startsWithM3U8(first)
	if manifest {
		var raw []byte
		if response.Header().Get("Content-Range") != "" {
			response.Close()
			delete(headers, "Range")
			delete(headers, "If-Range")
			reopened, err := playback.OpenMedia(request.Context(), app.Sources, entry, headers)
			if err != nil {
				app.proxyError(writer, entry, err)
				return
			}
			raw, err = io.ReadAll(io.LimitReader(reopened, 8*1024*1024+1))
			final = reopened.FinalURL()
			reopened.Close()
			if err != nil {
				app.errorResponse(writer, false, err, http.StatusBadGateway)
				return
			}
		} else {
			rest, err := io.ReadAll(io.LimitReader(response, 8*1024*1024))
			response.Close()
			if err != nil {
				app.errorResponse(writer, false, err, http.StatusBadGateway)
				return
			}
			raw = append(first, rest...)
		}
		if len(raw) > 8*1024*1024 {
			app.errorResponse(writer, false, errors.New("播放清单过大"), http.StatusBadGateway)
			return
		}
		if dash {
			app.writeDASH(writer, entry, raw, final)
			return
		}
		app.writeHLS(writer, entry, raw, final, transform, intQuery(request.URL.Query(), "hlsWatch", 0))
		return
	}
	defer response.Close()
	if proxyResponse, ok := response.(*playback.ProxyResponse); ok {
		app.writeProxyResponse(writer, request, proxyResponse)
		return
	}
	writer.Header().Set("Content-Type", response.Header().Get("Content-Type"))
	if writer.Header().Get("Content-Type") == "" {
		writer.Header().Set("Content-Type", "application/octet-stream")
	}
	for _, name := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if value := response.Header().Get(name); value != "" {
			writer.Header().Set(name, value)
		}
	}
	writer.WriteHeader(response.StatusCode())
	flusher, _ := writer.(http.Flusher)
	if _, err := writer.Write(first); err != nil {
		return
	}
	if flusher != nil && len(first) > 0 && response.Header().Get("Content-Length") != strconv.Itoa(len(first)) {
		flusher.Flush()
	}
	size, _ := strconv.Atoi(response.Header().Get("Content-Length"))
	if handled, err := copyAhead(writer, request, response, size-len(first)); handled {
		if err != nil && request.Context().Err() == nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	buffer := make([]byte, 64*1024)
	for {
		count, err := response.Read(buffer)
		if count > 0 {
			if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
				return
			}
			// Deliver short reads before waiting for more upstream data.
			if flusher != nil && count < len(buffer) {
				flusher.Flush()
			}
		}
		if err != nil {
			// Preserve a read failure even for a chunked response. A clean
			// EOF here would make an incomplete download look finished.
			if err != io.EOF && request.Context().Err() == nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

func (app *App) proxyError(writer http.ResponseWriter, entry *playback.Entry, err error) {
	var upstream *playback.UpstreamError
	if errors.As(err, &upstream) {
		label := "上游媒体"
		status := upstream.Code
		if entry.ProxySource != "" {
			label = "站源的 TVBox 本机代理"
			if upstream.Code < 400 {
				status = http.StatusBadGateway
			}
		}
		writeJSON(writer, map[string]any{"error": label + " HTTP " + strconv.Itoa(upstream.Code), "upstream_status": upstream.Code}, status)
		return
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		app.errorResponse(writer, false, &playback.Error{Code: "media_connection_refused", Message: "视频连接被拒绝，请稍后重新选集或更换线路。"}, http.StatusBadGateway)
		return
	}
	var operation *net.OpError
	if errors.As(err, &operation) && errors.Is(operation.Err, syscall.ECONNREFUSED) {
		app.errorResponse(writer, false, &playback.Error{Code: "media_connection_refused", Message: "视频连接被拒绝，请稍后重新选集或更换线路。"}, http.StatusBadGateway)
		return
	}
	app.errorResponse(writer, false, err, http.StatusBadGateway)
}

func (app *App) encryptedProxy(writer http.ResponseWriter, request *http.Request, key string, entry *playback.Entry, transform map[string]any) {
	app.segmentMu.Lock()
	cached, ok := app.segmentCache[key]
	app.segmentMu.Unlock()
	var raw []byte
	if ok && cached.until.After(time.Now()) {
		raw = cached.raw
	} else {
		response, err := httpx.Upstream(entry.URL, entry.Headers)
		if err != nil {
			app.errorResponse(writer, false, err, http.StatusBadGateway)
			return
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024*1024+1))
		response.Body.Close()
		if err != nil {
			app.errorResponse(writer, false, err, http.StatusBadGateway)
			return
		}
		if len(body) > 64*1024*1024 {
			app.errorResponse(writer, false, errors.New("视频分片过大"), http.StatusBadGateway)
			return
		}
		raw, err = playback.DecodeSegment(body, transform)
		if err != nil {
			app.errorResponse(writer, false, err, http.StatusBadGateway)
			return
		}
		app.segmentMu.Lock()
		total := len(raw)
		for _, item := range app.segmentCache {
			total += len(item.raw)
		}
		for len(app.segmentCache) > 0 && total > 64*1024*1024 {
			for oldKey, item := range app.segmentCache {
				total -= len(item.raw)
				delete(app.segmentCache, oldKey)
				break
			}
		}
		app.segmentCache[key] = segmentEntry{until: time.Now().Add(5 * time.Minute), raw: raw}
		app.segmentMu.Unlock()
	}
	match := startRangePattern.FindStringSubmatch(request.Header.Get("Range"))
	start, end := 0, len(raw)-1
	if match != nil {
		start, _ = strconv.Atoi(match[1])
		if match[2] != "" {
			if parsed, err := strconv.Atoi(match[2]); err == nil && parsed < end {
				end = parsed
			}
		}
		if start > end {
			writeJSON(writer, map[string]any{"error": "Invalid range"}, http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	writer.Header().Set("Content-Type", "video/mp2t")
	writer.Header().Set("Accept-Ranges", "bytes")
	if match != nil {
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(raw)))
	}
	writer.Header().Set("Content-Length", strconv.Itoa(end-start+1))
	if match != nil {
		writer.WriteHeader(http.StatusPartialContent)
	} else {
		writer.WriteHeader(http.StatusOK)
	}
	_, _ = writer.Write(raw[start : end+1])
}

func (app *App) quarkStream(writer http.ResponseWriter, request *http.Request, entry *playback.Entry) bool {
	value := request.Header.Get("Range")
	match := startRangePattern.FindStringSubmatch(value)
	if value != "" && match == nil {
		return false
	}
	start := 0
	requestedEnd := -1
	if match != nil {
		start, _ = strconv.Atoi(match[1])
		if match[2] != "" {
			requestedEnd, _ = strconv.Atoi(match[2])
		}
	}
	if requestedEnd >= 0 && requestedEnd < start {
		return false
	}
	block := 8 * 1024 * 1024
	headers := map[string]string{}
	for key, item := range entry.Headers {
		headers[key] = item
	}
	headers["Accept-Encoding"] = "identity"
	end := start + block - 1
	if requestedEnd >= 0 && requestedEnd < end {
		end = requestedEnd
	}
	rangeHeaders := map[string]string{}
	for key, item := range headers {
		rangeHeaders[key] = item
	}
	rangeHeaders["Range"] = fmt.Sprintf("bytes=%d-%d", start, end)
	if validator := request.Header.Get("If-Range"); validator != "" {
		rangeHeaders["If-Range"] = validator
	}
	response, err := httpx.Upstream(entry.URL, rangeHeaders)
	if err != nil {
		code := http.StatusBadGateway
		var upstream *httpx.StatusError
		if errors.As(err, &upstream) {
			code = upstream.Code
		}
		writeJSON(writer, map[string]any{"error": "上游媒体 HTTP " + strconv.Itoa(code), "upstream_status": code}, code)
		return true
	}
	initial := parseContentRange(response.Header.Get("Content-Range"))
	if response.StatusCode != http.StatusPartialContent || initial == nil || initial[0] != start || initial[1] != minInt(end, initial[2]-1) {
		response.Body.Close()
		return false
	}
	total := initial[2]
	etag := response.Header.Get("ETag")
	modified := response.Header.Get("Last-Modified")
	last := total - 1
	if requestedEnd >= 0 && requestedEnd < last {
		last = requestedEnd
	}
	writer.Header().Set("Content-Type", response.Header.Get("Content-Type"))
	if writer.Header().Get("Content-Type") == "" {
		writer.Header().Set("Content-Type", "application/octet-stream")
	}
	writer.Header().Set("Accept-Ranges", "bytes")
	for _, name := range []string{"ETag", "Last-Modified"} {
		if value := response.Header.Get(name); value != "" {
			writer.Header().Set(name, value)
		}
	}
	writer.Header().Set("Content-Length", strconv.Itoa(last-start+1))
	if match != nil {
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, last, total))
	}
	writer.Header().Set("Connection", "close")
	if match != nil {
		writer.WriteHeader(http.StatusPartialContent)
	} else {
		writer.WriteHeader(http.StatusOK)
	}
	position := start
	buffer := make([]byte, 256*1024)
	defer func() {
		if response != nil {
			response.Body.Close()
		}
	}()
	for position <= last {
		stop := position + block - 1
		if stop > last {
			stop = last
		}
		current := parseContentRange(response.Header.Get("Content-Range"))
		if response.StatusCode != http.StatusPartialContent || current == nil || current[0] != position || current[1] != stop || current[2] != total {
			return true
		}
		if (etag != "" && response.Header.Get("ETag") != "" && etag != response.Header.Get("ETag")) ||
			(modified != "" && response.Header.Get("Last-Modified") != "" && modified != response.Header.Get("Last-Modified")) {
			return true
		}
		remaining := stop - position + 1
		if handled, err := copyAhead(writer, request, response.Body, remaining); handled {
			if err != nil {
				return true
			}
			remaining = 0
		}
		for remaining > 0 {
			wanted := len(buffer)
			if remaining < wanted {
				wanted = remaining
			}
			count, err := response.Body.Read(buffer[:wanted])
			if count > 0 {
				if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
					return true
				}
				remaining -= count
			}
			if err != nil && remaining > 0 {
				return true
			}
		}
		response.Body.Close()
		response = nil
		position = stop + 1
		if position <= last {
			rangeHeaders["Range"] = fmt.Sprintf("bytes=%d-%d", position, minInt(position+block-1, last))
			next, err := httpx.Upstream(entry.URL, rangeHeaders)
			if err != nil {
				return true
			}
			response = next
		}
	}
	return true
}

func parseContentRange(value string) []int {
	match := contentRange.FindStringSubmatch(value)
	if match == nil {
		return nil
	}
	start, err1 := strconv.Atoi(match[1])
	stop, err2 := strconv.Atoi(match[2])
	total, err3 := strconv.Atoi(match[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil
	}
	return []int{start, stop, total}
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func (app *App) writeDASH(writer http.ResponseWriter, entry *playback.Entry, raw []byte, final string) {
	var failure error
	register := func(target string, template bool) string {
		if failure != nil {
			return ""
		}
		valid, err := httpx.ValidURL(target)
		if err != nil {
			failure = err
			return ""
		}
		parts, err := url.Parse(valid)
		if err != nil {
			failure = err
			return ""
		}
		if tvbox.ProxyParams(valid) != nil {
			failure = &playback.Error{Code: "source_proxy_unsupported", Message: "DASH 清单包含当前应用不支持的 TVBox 本机代理。"}
			return ""
		}
		headers := entry.Headers
		if !sameOrigin(parts, entry.Origin) {
			headers = filterHeaders(entry.Headers, map[string]bool{"user-agent": true, "accept": true})
		}
		parent := joinURL(valid, ".")
		if template {
			parent = parts.Scheme + "://" + parts.Host + "/"
		}
		relative := lastPathSegment(parts.Path)
		if template {
			relative = strings.TrimPrefix(parts.Path, "/")
		}
		if parts.RawQuery != "" {
			relative += "?" + parts.RawQuery
		}
		registered, err := app.mediaAddress(parent, headers, entry.Origin, "", nil, "")
		if err != nil {
			failure = err
			return ""
		}
		return "/dash/" + lastSegment(registered) + "/" + relative
	}
	rewritten, err := media.RewriteDASH(raw, final, register)
	if failure != nil {
		app.errorResponse(writer, false, failure, http.StatusBadGateway)
		return
	}
	if err != nil {
		app.errorResponse(writer, false, err, http.StatusBadGateway)
		return
	}
	sendData(writer, rewritten, "application/dash+xml", http.StatusOK, "no-store")
}

// VLC can stop requesting data after a single missing segment. Confirm a
// VOD 404 once before returning it, then notify the page via the native hub.
// Downloads, live playlists and hls.js do not carry this playback marker.
func (app *App) openPlaybackMedia(request *http.Request, entry *playback.Entry, headers map[string]string) (playback.Response, error) {
	ctx := request.Context()
	watch := intQuery(request.URL.Query(), "vodPart", 0)
	if watch <= 0 || app.Native == nil || request.Method != http.MethodGet {
		return playback.OpenMedia(ctx, app.Sources, entry, headers)
	}
	for attempt := 0; ; attempt++ {
		response, err := playback.OpenMedia(ctx, app.Sources, entry, headers)
		var status int
		var upstream *playback.UpstreamError
		if err == nil {
			status = response.StatusCode()
		} else if errors.As(err, &upstream) {
			status = upstream.Code
		}
		if status == http.StatusNotFound && attempt == 0 {
			if response != nil {
				response.Close()
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
				continue
			}
		}
		if ctx.Err() == nil && (status == http.StatusNotFound || status/100 == 2) {
			app.Native.Hub().Publish(map[string]any{"type": "vodPart", "watch": watch, "status": status})
		}
		return response, err
	}
}

func (app *App) writeHLS(writer http.ResponseWriter, entry *playback.Entry, raw []byte, final string, transform map[string]any, watch int) {
	content := strings.TrimPrefix(string(raw), "\uFEFF")
	if len(content) > 8*1024*1024 {
		app.errorResponse(writer, false, errors.New("HLS 清单过大"), http.StatusBadGateway)
		return
	}
	finalURL, _ := url.Parse(final)
	var failure error
	rewrite := func(uri, extension string, encrypted *bool) string {
		if failure != nil {
			return ""
		}
		target := joinURL(final, tvbox.HTTPURL(uri))
		targetURL, err := url.Parse(target)
		if err != nil {
			failure = err
			return ""
		}
		uriURL, err := url.Parse(uri)
		if err != nil {
			failure = err
			return ""
		}
		if entry.ProxySource == "" && uriURL.Scheme == "" && !strings.HasPrefix(uri, "//") && targetURL.RawQuery == "" {
			if finalURL != nil && finalURL.RawQuery != "" {
				target += "?" + finalURL.RawQuery
				targetURL, _ = url.Parse(target)
			}
		}
		allowed := map[string]bool{"user-agent": true, "accept": true}
		if transform != nil {
			allowed["referer"] = true
		}
		headers := entry.Headers
		if !sameOrigin(targetURL, entry.Origin) {
			headers = filterHeaders(entry.Headers, allowed)
		}
		childTransform := transform
		if transform != nil && encrypted != nil {
			childTransform = copyMap(transform)
			childTransform["encrypted"] = *encrypted
			if text(transform["kind"]) == "iqiyi4k" {
				existing := map[string]bool{}
				for key := range targetURL.Query() {
					existing[key] = true
				}
				extra := []string{}
				if finalURL != nil {
					for _, item := range strings.Split(finalURL.RawQuery, "&") {
						if item == "" {
							continue
						}
						name := strings.SplitN(item, "=", 2)[0]
						if !existing[name] {
							extra = append(extra, item)
						}
					}
				}
				if joined := strings.Join(extra, "&"); joined != "" {
					if targetURL.RawQuery != "" {
						targetURL.RawQuery += "&"
					}
					targetURL.RawQuery += joined
					target = targetURL.String()
				}
			}
		}
		proxyParams := tvbox.ProxyParams(target)
		owner := ""
		if proxyParams != nil && tvbox.ProxySourceType(proxyParams) == tvbox.ProxySourceType(tvbox.ProxyParams(final)) {
			owner = entry.ProxySource
		} else if playback.IsCatPawMedia(target) && sameOrigin(targetURL, entry.Origin) {
			owner = entry.ProxySource
		}
		if proxyParams != nil && owner == "" {
			failure = &playback.Error{Code: "source_proxy_unsupported", Message: "播放清单包含当前应用不支持的 TVBox 本机代理。"}
			return ""
		}
		registered, err := app.mediaAddress(target, headers, entry.Origin, extension, childTransform, owner)
		if err != nil {
			failure = err
			return ""
		}
		return registered
	}
	lines := []string{}
	childPlaylist := false
	vod := strings.Contains(content, "#EXT-X-ENDLIST") || strings.Contains(content, "#EXT-X-PLAYLIST-TYPE:VOD")
	encrypted := true
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "#") {
			if transform != nil && strings.HasPrefix(line, "#EXT-X-PRIVINF") {
				encrypted = !strings.Contains(line, "DRM_NOTENCRYPT")
			}
			hint := ".key"
			if strings.HasPrefix(line, "#EXT-X-MAP:") {
				hint = ".mp4"
			} else if strings.HasPrefix(line, "#EXT-X-MEDIA:") || strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") {
				hint = ".m3u8"
			}
			line = uriPattern.ReplaceAllStringFunc(line, func(match string) string {
				groups := uriPattern.FindStringSubmatch(match)
				return `URI="` + rewrite(groups[1], hint, nil) + `"`
			})
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				childPlaylist = true
			}
		} else if strings.TrimSpace(line) != "" {
			var crypt *bool
			if !childPlaylist && transform != nil {
				value := false
				if text(transform["kind"]) == "youku4k" {
					value = encrypted
				} else if parsed, err := url.Parse(line); err == nil {
					value = strings.Contains(parsed.Path, ".bbts")
				}
				crypt = &value
			}
			extension := ".ts"
			if childPlaylist {
				extension = ".m3u8"
			}
			line = rewrite(strings.TrimSpace(line), extension, crypt)
			// Tag main variants and completed media playlists only. URI
			// attributes (subtitles, keys, alternate audio) are independent.
			if watch > 0 {
				if childPlaylist {
					line += "?hlsWatch=" + strconv.Itoa(watch)
				} else if vod {
					line += "?vodPart=" + strconv.Itoa(watch)
				}
			}
			childPlaylist = false
		}
		lines = append(lines, line)
	}
	if failure != nil {
		app.errorResponse(writer, false, failure, http.StatusBadGateway)
		return
	}
	sendData(writer, []byte(strings.Join(lines, "\n")+"\n"), "application/vnd.apple.mpegurl", http.StatusOK, "no-store")
}

func (app *App) writeProxyResponse(writer http.ResponseWriter, request *http.Request, response *playback.ProxyResponse) {
	size := response.Size
	_, _ = response.Seek(0, io.SeekStart)
	match := rangePattern.FindStringSubmatch(request.Header.Get("Range"))
	mimeType := response.ContentType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	status := http.StatusOK
	if match != nil && (match[1] != "" || match[2] != "") {
		start := size - 1
		if match[1] != "" {
			start, _ = strconv.Atoi(match[1])
		} else if match[2] != "" {
			second, _ := strconv.Atoi(match[2])
			start = size - second
			if start < 0 {
				start = 0
			}
		}
		end := size - 1
		if match[1] != "" && match[2] != "" {
			if parsed, err := strconv.Atoi(match[2]); err == nil && parsed < end {
				end = parsed
			}
		}
		if start > end {
			writer.Header().Set("Content-Range", "bytes */"+strconv.Itoa(size))
			writer.Header().Set("Content-Length", "0")
			writer.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		_, _ = response.Seek(int64(start), io.SeekStart)
		size = end - start + 1
		status = http.StatusPartialContent
	}
	writer.Header().Set("Content-Type", mimeType)
	writer.Header().Set("Accept-Ranges", "bytes")
	writer.Header().Set("Content-Length", strconv.Itoa(size))
	writer.WriteHeader(status)
	buffer := make([]byte, 256*1024)
	remaining := size
	for remaining > 0 {
		wanted := len(buffer)
		if remaining < wanted {
			wanted = remaining
		}
		count, err := response.Read(buffer[:wanted])
		if count > 0 {
			if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
				return
			}
			remaining -= count
		}
		if err != nil {
			return
		}
	}
}
