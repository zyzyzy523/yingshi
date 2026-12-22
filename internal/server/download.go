package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/jsonutil"
	"yingshi/internal/media"
	"yingshi/internal/source"
)

const (
	downloadUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/134.0.0.0 Safari/537.36"
	maxHLSPlaylist         = 8 << 20
	maxHLSSegments         = 4000
	defaultDownloadWorkers = 4
	maxDownloadWorkers     = 16
)

// downloadJob tracks one saved video.
type downloadJob struct {
	id            string
	media         string
	started       int64
	segments      bool
	title         string
	path          string
	state         string
	errText       string
	done          int64
	total         int64
	retrying      bool
	verified      int64
	verifyTotal   int64
	workers       int
	cancel        context.CancelFunc
	pausing       bool
	discardOnStop bool
	upstream      downloadMedia
	origin        downloadOrigin
	// Only the active worker mutates the checkpoint. The state transition
	// under downloadMu hands it back to the task before a manual retry.
	checkpoint downloadCheckpoint
}

func downloadID() string {
	buffer := make([]byte, 8)
	_, _ = rand.Read(buffer)
	return hex.EncodeToString(buffer)
}

func sanitizeFileName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			return '_'
		}
		if r < 32 {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(strings.TrimRight(name, ". "))
	if name == "" {
		return "视频"
	}
	runes := []rune(name)
	for len(runes) > 80 || len(string(runes)) > 210 {
		runes = runes[:len(runes)-1]
	}
	name = string(runes)
	return name
}

func (app *App) downloadDirectory() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(apppaths.WorkDir(), "downloads")
	}
	return filepath.Join(home, "Downloads", "好看视频")
}

func (app *App) downloadPartPath(job *downloadJob) string {
	return filepath.Join(app.downloadDirectory(), sanitizeFileName(job.title)+"."+job.id+".part")
}

func (app *App) downloadStagePath(job *downloadJob) string {
	return filepath.Join(app.downloadDirectory(), ".yingshi-segments-"+job.id)
}

func readDownloadWorkers() int {
	raw, err := os.ReadFile(apppaths.DownloadSettingsPath())
	if err == nil {
		settings, err := jsonutil.DecodeObject(raw)
		if workers, ok := integerValue(settings["workers"]); err == nil && ok && workers >= 1 && workers <= maxDownloadWorkers {
			return workers
		}
	}
	return defaultDownloadWorkers
}

func (app *App) downloadSettings() map[string]any {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	return map[string]any{"workers": app.downloadWorkers, "max_workers": maxDownloadWorkers}
}

func (app *App) saveDownloadSettings(value any) error {
	workers, ok := integerValue(value)
	if !ok || workers < 1 || workers > maxDownloadWorkers {
		return fmt.Errorf("下载并发数必须是 1 到 %d 的整数", maxDownloadWorkers)
	}
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	if err := appconfig.WriteAtomic(apppaths.DownloadSettingsPath(), map[string]int{"workers": workers}); err != nil {
		return errors.New("无法保存下载设置，请检查应用数据目录")
	}
	app.downloadWorkers = workers
	return nil
}

func (app *App) startDownload(media, title string, origin downloadOrigin) (map[string]any, error) {
	media = strings.TrimSpace(media)
	entry := app.Registry.Get(strings.TrimPrefix(media, "/media/"))
	if !strings.HasPrefix(media, "/media/") || entry == nil {
		return nil, errors.New("下载地址已失效，请重新播放")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = "视频"
	}
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	if app.downloadsClosed {
		return nil, errors.New("应用正在退出")
	}
	var job *downloadJob
	for _, other := range app.downloads {
		if other.media != media && (!origin.usable() || other.origin != origin) {
			continue
		}
		if other.state == "running" {
			return other.snapshot(), nil
		}
		if app.removeMissingDownload(other) {
			continue
		}
		if other.state != "done" && (job == nil || other.started > job.started) {
			job = other
		}
	}
	upstream := savedDownloadMedia(media, entry)
	if job == nil {
		job = &downloadJob{id: downloadID(), title: title, media: media, upstream: upstream, origin: origin}
	} else {
		job.setDownloadMedia(media, upstream)
	}
	return app.launchDownload(job)
}

func (job *downloadJob) setDownloadMedia(route string, upstream downloadMedia) {
	checkpoint := &job.checkpoint
	if job.upstream.URL != upstream.URL && checkpoint.manifest == "" && checkpoint.size > 0 &&
		downloadValidator(checkpoint.etag, checkpoint.modified) == "" && !checkpoint.complete {
		checkpoint.verifyPrefix = true
	}
	job.media, job.upstream = route, upstream
	checkpoint.playlist = nil
}

func (app *App) resumeDownload(id string) (map[string]any, error) {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	job := app.downloads[id]
	if job == nil || app.removeMissingDownload(job) {
		return nil, errors.New("下载任务不存在")
	}
	if job.state == "running" || job.state == "done" {
		return job.snapshot(), nil
	}
	if app.downloadsClosed {
		return nil, errors.New("应用正在退出")
	}
	route, err := job.upstream.register(app.Registry)
	if err != nil {
		return nil, err
	}
	job.setDownloadMedia(route, job.upstream)
	return app.launchDownload(job)
}

// launchDownload is called with downloadMu held.
func (app *App) launchDownload(job *downloadJob) (map[string]any, error) {
	ctx, cancel := context.WithCancel(context.Background())
	oldStarted := job.started
	job.started = time.Now().UnixNano()
	if err := app.saveDownload(job); err != nil {
		job.started = oldStarted
		cancel()
		return nil, errors.New("无法保存下载记录，请检查应用数据目录")
	}
	job.state, job.errText, job.cancel, job.discardOnStop = "running", "", cancel, false
	job.workers = app.downloadWorkers
	app.downloads[job.id] = job
	result := job.snapshot()
	app.downloadWG.Go(func() { app.runDownload(ctx, job, cancel) })
	return result, nil
}

// snapshot is called with downloadMu held. A failed job is a valid response,
// so keep its message separate from the API's top-level error field.
func (job *downloadJob) snapshot() map[string]any {
	return map[string]any{"id": job.id, "title": job.title, "media": job.media, "state": job.state,
		"done": job.done, "total": job.total, "segments": job.segments, "path": job.path,
		"message": job.errText, "retrying": job.retrying, "pausing": job.pausing,
		"verified": job.verified, "verify_total": job.verifyTotal,
		"resumable": job.state == "paused" || (job.state == "error" && job.done > 0)}
}
func (app *App) downloadStatus(id string) map[string]any {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	if id != "" {
		if job := app.downloads[id]; job != nil && !app.removeMissingDownload(job) {
			return job.snapshot()
		}
		return map[string]any{"error": "下载任务不存在"}
	}
	jobs := make([]*downloadJob, 0, len(app.downloads))
	for _, job := range app.downloads {
		if !app.removeMissingDownload(job) {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].started > jobs[j].started })
	items := make([]map[string]any, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, job.snapshot())
	}
	return map[string]any{"items": items, "directory": app.downloadDirectory()}
}

// Only open the application's own folder, never a path supplied by the page.
func (app *App) openDownloadDirectory() error {
	dir := app.downloadDirectory()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	program := "xdg-open"
	switch runtime.GOOS {
	case "darwin":
		program = "/usr/bin/open"
	case "windows":
		program = "explorer.exe"
	}
	cmd := exec.Command(program, dir)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// Deleting a record leaves the video and any partial data on disk.
func (app *App) deleteDownloadRecord(id string) error {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	job := app.downloads[id]
	if job == nil {
		return nil
	}
	if job.state == "running" {
		return errors.New("下载进行中，暂时无法删除记录")
	}
	return app.forgetDownload(job)
}

// Use the same checkpoint path as a clean shutdown. The worker still owns
// the partial file until it has finished writing and changed state to paused.
func (app *App) pauseDownload(id string) error {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	job := app.downloads[id]
	if job == nil {
		return errors.New("下载任务不存在")
	}
	if job.state == "running" && !job.discardOnStop && !job.pausing {
		job.pausing = true
		job.cancel()
	}
	return nil
}

func (app *App) cancelDownload(id string) map[string]any {
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	if job := app.downloads[id]; job != nil {
		if job.state == "running" {
			job.discardOnStop = true
			job.cancel()
		} else if job.state == "error" || job.state == "paused" || job.state == "canceled" {
			if err := job.discard(); err != nil {
				return map[string]any{"error": "无法删除未完成的下载文件"}
			}
			if err := app.forgetDownload(job); err != nil {
				return map[string]any{"error": err.Error()}
			}
		}
	}
	return map[string]any{"ok": true}
}

// CloseDownloads stops transfers and waits for workers to save their checkpoints.
func (app *App) CloseDownloads() {
	app.downloadMu.Lock()
	app.downloadsClosed = true
	for _, job := range app.downloads {
		if job.state == "running" {
			job.cancel()
		}
	}
	app.downloadMu.Unlock()
	app.downloadWG.Wait()
}

func (app *App) setDownloadProgress(job *downloadJob, done, total int64) {
	app.downloadMu.Lock()
	job.done, job.total = done, total
	app.downloadMu.Unlock()
}

func (app *App) runDownload(ctx context.Context, job *downloadJob, cancel context.CancelFunc) {
	defer cancel()
	err := app.saveMedia(ctx, job)
	var status *downloadHTTPError
	if ctx.Err() == nil && job.origin.usable() &&
		errors.As(err, &status) && status.mayBeExpired() {
		app.downloadMu.Lock()
		job.retrying = true
		app.downloadMu.Unlock()
		if refreshed := app.refreshDownloadMedia(ctx, job); refreshed == nil {
			err = app.saveMedia(ctx, job)
		} else {
			err = refreshed
		}
	}
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	job.cancel = nil
	job.pausing = false
	job.retrying = false
	switch {
	case err == nil:
		job.state = "done"
		app.removeDownloadRecord(job)
	case ctx.Err() != nil && job.discardOnStop:
		if err := job.discard(); err == nil {
			job.state = "canceled"
			app.removeDownloadRecord(job)
		} else {
			job.state, job.errText = "error", "无法删除未完成的下载文件"
		}
	case ctx.Err() != nil:
		job.state = "paused"
	default:
		job.state = "error"
		job.errText = err.Error()
		if job.done == 0 {
			_ = job.discard()
		}
		fmt.Fprintln(os.Stderr, "下载失败：", job.title, "·", err)
	}
	if job.state == "paused" || job.state == "error" {
		if err := app.saveDownload(job); err != nil {
			job.errText = "无法保存下载断点，请检查应用数据目录"
			fmt.Fprintln(os.Stderr, job.errText, "·", err)
		}
	}
}

func (app *App) refreshDownloadMedia(ctx context.Context, job *downloadJob) error {
	if app.Sources == nil {
		return errors.New("下载地址已失效，请重新播放原视频后继续下载")
	}
	result, _, err := app.querySource(ctx, map[string]any{"source": job.origin.Source, "action": "play",
		"params": map[string]any{"flag": job.origin.Line, "id": job.origin.Episode}})
	if err != nil {
		return errors.New("下载地址已失效，请重新播放原视频后继续下载")
	}
	route := text(object(result)["url"])
	entry := app.Registry.Get(strings.TrimPrefix(route, "/media/"))
	if !strings.HasPrefix(route, "/media/") || entry == nil {
		return errors.New("当前线路未返回可续传的地址，请重新播放原视频")
	}
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	job.setDownloadMedia(route, savedDownloadMedia(route, entry))
	return nil
}

func (app *App) retainDownloadSource(job *downloadJob) func() {
	if app.Sources == nil || !job.origin.usable() {
		return nil
	}
	address, err := url.Parse(job.upstream.URL)
	if err != nil || !isLoopbackHost(address.Hostname()) {
		return nil
	}
	cfg, err := app.config()
	if err != nil {
		return nil
	}
	if owner := findSource(cfg, job.origin.Source); owner != nil {
		// A source can serve media from its own loopback server. Keep its
		// runtime alive while the transfer is using that address.
		_, release, _ := app.Sources.CheckoutKey(source.Key(owner))
		return release
	}
	return nil
}

func isInvalidMedia(head []byte) bool {
	data := bytes.TrimSpace(head)
	return len(head) == 0 || media.IsDASH(head) || bytes.HasPrefix(data, []byte("<")) || bytes.HasPrefix(data, []byte("{"))
}

// mediaPlaylist resolves master playlists (variants) down to a media playlist
// and returns its body together with the address it was served from.
func (app *App) mediaPlaylist(ctx context.Context, address string, body io.Reader) ([]byte, string, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxHLSPlaylist+1))
	if err != nil {
		return nil, "", transientDownloadError{err}
	}
	for depth := 0; depth < 3 && bytes.Contains(raw, []byte("#EXT-X-STREAM-INF")); depth++ {
		if len(raw) > maxHLSPlaylist {
			return nil, "", errors.New("视频清单过大")
		}
		if bytes.Contains(raw, []byte("TYPE=AUDIO")) && bytes.Contains(raw, []byte("AUDIO=")) {
			return nil, "", errors.New("该线路音视频分离，请更换合并音轨的线路下载")
		}
		base, err := url.Parse(address)
		if err != nil {
			return nil, "", err
		}
		lines := strings.Split(string(raw), "\n")
		variant, best := "", -1.0
		for index := 0; index < len(lines); index++ {
			line := strings.TrimSpace(lines[index])
			if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				continue
			}
			bandwidth := 0.0
			if value := playlistAttribute(line, "BANDWIDTH"); value != "" {
				bandwidth, _ = strconv.ParseFloat(value, 64)
			}
			for next := index + 1; next < len(lines); next++ {
				candidate := strings.TrimSpace(lines[next])
				if candidate == "" || strings.HasPrefix(candidate, "#") {
					continue
				}
				if bandwidth > best {
					best, variant = bandwidth, candidate
				}
				break
			}
		}
		if variant == "" {
			break
		}
		resolved, err := base.Parse(variant)
		if err != nil {
			return nil, "", err
		}
		if !localMedia(base, resolved) {
			return nil, "", errors.New("无效的清单地址")
		}
		address = resolved.String()
		response, err := openDownload(ctx, address, "", "")
		if err != nil {
			return nil, "", err
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, "", downloadStatusError("读取清单失败", response.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(response.Body, maxHLSPlaylist+1))
		response.Body.Close()
		if err != nil {
			return nil, "", transientDownloadError{err}
		}
	}
	if len(raw) > maxHLSPlaylist || !startsWithM3U8(raw) || bytes.Contains(raw, []byte("#EXT-X-STREAM-INF:")) {
		return nil, "", errors.New("无法读取视频清单")
	}
	if !bytes.Contains(raw, []byte("#EXT-X-ENDLIST")) {
		return nil, "", errors.New("直播或尚未结束的视频暂不支持下载")
	}
	return raw, address, nil
}

func localMedia(base, target *url.URL) bool {
	return target.Scheme == base.Scheme && target.Host == base.Host && target.User == nil &&
		strings.HasPrefix(target.Path, "/media/") && !strings.Contains(strings.TrimPrefix(target.Path, "/media/"), "/")
}

type downloadSegment struct {
	address        string
	offset, length int64
	key            *hlsAESKey
	sequence       uint64
}

func playlistSegments(base *url.URL, raw []byte) ([]downloadSegment, error) {
	var segments []downloadSegment
	var pending string
	var key *hlsAESKey
	var startSequence, mediaCount uint64
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		initialization := false
		switch {
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			var err error
			key, err = parseHLSKey(base, line)
			if err != nil {
				return nil, err
			}
			continue
		case line == "#EXT-X-I-FRAMES-ONLY":
			return nil, errors.New("仅包含关键帧的视频清单不支持下载")
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			var err error
			startSequence, err = strconv.ParseUint(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
			if err != nil || mediaCount != 0 {
				return nil, errors.New("视频清单的分片序号无效")
			}
			continue
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			if len(segments) > 0 {
				return nil, errors.New("暂不支持多个初始化分片")
			}
			if key != nil && key.iv == nil {
				return nil, errors.New("加密的 HLS 初始化分片缺少显式初始化向量")
			}
			initialization = true
			pending = playlistAttribute(line, "BYTERANGE")
			line = playlistAttribute(line, "URI")
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pending = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			continue
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		}
		resolved, err := base.Parse(line)
		if line == "" || err != nil || !localMedia(base, resolved) {
			return nil, errors.New("无效的视频分片地址")
		}
		item := downloadSegment{address: resolved.String(), key: key}
		if !initialization {
			item.sequence = startSequence + mediaCount
			if item.sequence < startSequence {
				return nil, errors.New("视频清单的分片序号无效")
			}
			mediaCount++
		}
		if pending != "" {
			length, offset, explicit := strings.Cut(pending, "@")
			item.length, err = strconv.ParseInt(length, 10, 64)
			if err != nil || item.length <= 0 {
				return nil, errors.New("分片长度无效")
			}
			if explicit {
				item.offset, err = strconv.ParseInt(offset, 10, 64)
			} else if n := len(segments); n > 0 && segments[n-1].address == item.address && segments[n-1].length > 0 {
				item.offset = segments[n-1].offset + segments[n-1].length
			} else {
				return nil, errors.New("分片偏移量缺失")
			}
			if err != nil || item.offset < 0 || item.offset+item.length <= 0 {
				return nil, errors.New("分片范围无效")
			}
			pending = ""
		}
		if len(segments) >= maxHLSSegments {
			return nil, errors.New("视频分片过多")
		}
		segments = append(segments, item)
	}
	if len(segments) == 0 || pending != "" {
		return nil, errors.New("无法解析视频清单")
	}
	return segments, nil
}

// Stream into an independent temporary file so HLS segments can arrive out of order.
func (item downloadSegment) write(ctx context.Context, file *os.File, keys *hlsKeyCache) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	byteRange := ""
	if item.length > 0 {
		byteRange = fmt.Sprintf("bytes=%d-%d", item.offset, item.offset+item.length-1)
	}
	var decrypter cipher.BlockMode
	if item.key != nil {
		// Fetch the key before opening the segment, so a slow key request
		// never leaves an upstream video response waiting in memory.
		var err error
		decrypter, err = keys.decrypter(ctx, item.key, item.sequence)
		if err != nil {
			return err
		}
	}
	res, err := item.open(ctx, byteRange)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if decrypter != nil {
		size := res.ContentLength
		if item.length > 0 {
			size = item.length
		}
		return saveHLSEncrypted(file, res.Body, size, decrypter, item.offset == 0)
	}
	reader := bufio.NewReader(res.Body)
	if item.offset == 0 {
		head, err := reader.Peek(128)
		if len(head) == 0 && err != nil && err != io.EOF {
			return transientDownloadError{err}
		}
		if isInvalidMedia(head) || startsWithM3U8(head) {
			return errors.New("无效的视频分片")
		}
	}
	n, err := io.Copy(file, reader)
	if err != nil {
		var diskError *os.PathError
		if errors.As(err, &diskError) {
			return err
		}
		return transientDownloadError{err}
	}
	if n == 0 || (res.ContentLength >= 0 && n != res.ContentLength) || (item.length > 0 && n != item.length) {
		return transientDownloadError{errors.New("视频分片不完整")}
	}
	return nil
}

func (item downloadSegment) open(ctx context.Context, byteRange string) (*http.Response, error) {
	res, err := openDownload(ctx, item.address, byteRange, "")
	if err != nil {
		return nil, err
	}
	status := http.StatusOK
	if item.length > 0 {
		status = http.StatusPartialContent
	}
	if res.StatusCode != status {
		res.Body.Close()
		return nil, downloadStatusError("视频分片下载失败", res.StatusCode)
	}
	if item.length > 0 {
		r := parseContentRange(res.Header.Get("Content-Range"))
		if r == nil || int64(r[0]) != item.offset || int64(r[1]) != item.offset+item.length-1 || r[1] >= r[2] {
			res.Body.Close()
			return nil, errors.New("线路未按要求返回视频分片")
		}
	}
	return res, nil
}

func (app *App) saveHLS(ctx context.Context, job *downloadJob) error {
	checkpoint := &job.checkpoint
	file, err := app.openPartial(job)
	if err != nil {
		return err
	}
	defer file.Close()
	if checkpoint.stagingDir == "" {
		directory := app.downloadStagePath(job)
		if err := os.Mkdir(directory, 0700); err != nil {
			return err
		}
		checkpoint.stagingDir = directory
		checkpoint.stagedSegments = make(map[int]string)
	}
	keys := make([]hlsKeyCache, job.workers)
	for checkpoint.nextSegment < len(checkpoint.playlist) {
		start := checkpoint.nextSegment
		count := min(job.workers, len(checkpoint.playlist)-start)
		paths := make([]string, count)
		results := downloadBatch(count, func(i int) error {
			index := start + i
			if checkpoint.stagedSegments[index] != "" {
				return nil
			}
			path, err := app.stageHLSSegment(ctx, job, checkpoint.playlist[index], &keys[index%job.workers])
			if err == nil {
				paths[i] = path
				app.downloadMu.Lock()
				job.done++
				app.downloadMu.Unlock()
			}
			return err
		})
		for i, path := range paths {
			if path != "" {
				checkpoint.stagedSegments[start+i] = path
			}
		}
		for i, err := range results {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			index := start + i
			path := checkpoint.stagedSegments[index]
			staged, err := os.Open(path)
			if err != nil {
				return err
			}
			n, err := io.Copy(file, staged)
			staged.Close()
			if err != nil {
				return err
			}
			checkpoint.size += n
			checkpoint.nextSegment = index + 1
			delete(checkpoint.stagedSegments, index)
			_ = os.Remove(path)
		}
		app.downloadMu.Lock()
		job.retrying = false
		app.downloadMu.Unlock()
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := checkpoint.clearStagedSegments(); err != nil {
		return err
	}
	checkpoint.complete = true
	return nil
}

func (app *App) stageHLSSegment(ctx context.Context, job *downloadJob, item downloadSegment, keys *hlsKeyCache) (string, error) {
	var path string
	err := app.retryDownload(ctx, job, func() error {
		staged, err := os.CreateTemp(job.checkpoint.stagingDir, "segment-")
		if err != nil {
			return err
		}
		writeErr := item.write(ctx, staged, keys)
		closeErr := staged.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(staged.Name())
			if writeErr != nil {
				return writeErr
			}
			return closeErr
		}
		path = staged.Name()
		return nil
	})
	return path, err
}

func playlistAttribute(line, name string) string {
	_, line, _ = strings.Cut(line, ":")
	line = "," + line
	index := strings.Index(line, ","+name+"=")
	if index < 0 {
		return ""
	}
	value := line[index+len(name)+2:]
	if strings.HasPrefix(value, "\"") {
		value = value[1:]
		if end := strings.Index(value, "\""); end >= 0 {
			return value[:end]
		}
	}
	if end := strings.IndexAny(value, ", "); end >= 0 {
		return value[:end]
	}
	return value
}

// finishDownload renames the finished file with an extension matching its
// actual container and records the final path on the job.
func (app *App) finishDownload(ctx context.Context, job *downloadJob, temporary string) error {
	size := job.checkpoint.size
	if job.checkpoint.ranges != nil {
		size = job.checkpoint.total
	}
	info, err := os.Lstat(temporary)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return errors.New("临时视频文件不完整或已被修改，请取消后重新下载")
	}
	extension := sniffMediaExtension(temporary)
	base := strings.TrimSuffix(strings.TrimSuffix(temporary, ".part"), "."+job.id)
	app.downloadMu.Lock()
	defer app.downloadMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	final := base + extension
	for index := 2; ; index++ {
		if _, err := os.Lstat(final); os.IsNotExist(err) {
			break
		} else if err != nil {
			return err
		}
		final = fmt.Sprintf("%s (%d)%s", base, index, extension)
	}
	if err := os.Rename(temporary, final); err != nil {
		return err
	}
	job.path = final
	job.checkpoint = downloadCheckpoint{}
	return nil
}

func sniffMediaExtension(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ".mp4"
	}
	defer file.Close()
	head := make([]byte, 16)
	count, _ := file.Read(head)
	head = head[:count]
	switch {
	case len(head) > 0 && head[0] == 0x47:
		return ".ts"
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return ".mp4"
	case len(head) >= 4 && head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3:
		return ".mkv"
	case len(head) >= 3 && string(head[:3]) == "FLV":
		return ".flv"
	case len(head) >= 4 && string(head[:4]) == "RIFF":
		return ".avi"
	}
	return ".mp4"
}
