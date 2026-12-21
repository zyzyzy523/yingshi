package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"yingshi/internal/playback"
)

type downloadOrigin struct {
	Source  string `json:"source,omitempty"`
	Line    string `json:"line,omitempty"`
	Episode string `json:"episode,omitempty"`
}

func (origin downloadOrigin) usable() bool {
	return origin.Source != "" && origin.Episode != ""
}

// Store the original media registration, never the loopback URL or raw HLS keys.
type downloadMedia struct {
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers,omitempty"`
	Origin      string            `json:"origin,omitempty"`
	Extension   string            `json:"extension,omitempty"`
	Transform   map[string]any    `json:"transform,omitempty"`
	ProxySource string            `json:"proxy_source,omitempty"`
}

func savedDownloadMedia(route string, entry *playback.Entry) downloadMedia {
	return downloadMedia{URL: entry.URL, Headers: entry.Headers, Origin: entry.Origin,
		Extension: filepath.Ext(route), Transform: entry.Transform, ProxySource: entry.ProxySource}
}

func (media downloadMedia) register(registry *playback.Registry) (string, error) {
	return registry.Register(media.URL, media.Headers, media.Origin, media.Extension, media.Transform, media.ProxySource)
}

type savedDownload struct {
	Version      int              `json:"version"`
	Title        string           `json:"title"`
	Started      int64            `json:"started"`
	Media        downloadMedia    `json:"media"`
	Origin       downloadOrigin   `json:"episode,omitempty"`
	HasPartial   bool             `json:"has_partial,omitempty"`
	Size         int64            `json:"size,omitempty"`
	Total        int64            `json:"total,omitempty"`
	ETag         string           `json:"etag,omitempty"`
	LastModified string           `json:"last_modified,omitempty"`
	Ranges       []savedByteRange `json:"ranges,omitempty"`
	SingleStream bool             `json:"single_stream,omitempty"`
	VerifyPrefix bool             `json:"verify_prefix,omitempty"`
	Complete     bool             `json:"complete,omitempty"`
	Playlist     string           `json:"playlist,omitempty"`
	SegmentCount int              `json:"segment_count,omitempty"`
	NextSegment  int              `json:"next_segment,omitempty"`
	Staged       map[int]string   `json:"staged,omitempty"`
}

type savedByteRange struct {
	End     int64 `json:"end"`
	Written int64 `json:"written"`
}

// RestoreDownloads initializes the private task store before serving requests.
func (app *App) RestoreDownloads(directory string) error {
	app.downloadStore = directory
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	var invalid int
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !validDownloadID(id) || !file.Type().IsRegular() {
			continue
		}
		job, err := app.readDownload(id)
		if err != nil {
			invalid++
			continue
		}
		if !app.removeMissingDownload(job) {
			app.downloads[id] = job
		}
	}
	if invalid > 0 {
		return fmt.Errorf("%d 条下载记录无法恢复，已保留原文件", invalid)
	}
	return nil
}

func validDownloadID(id string) bool {
	if len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (app *App) readDownload(id string) (*downloadJob, error) {
	f, err := os.Open(filepath.Join(app.downloadStore, id+".json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var saved savedDownload
	decoder := json.NewDecoder(io.LimitReader(f, 2<<20))
	decoder.UseNumber()
	if err := decoder.Decode(&saved); err != nil {
		return nil, err
	}
	if saved.Version != 1 || saved.Size < 0 || saved.Total < -1 ||
		saved.NextSegment < 0 || saved.NextSegment > saved.SegmentCount ||
		saved.SegmentCount > maxHLSSegments || len(saved.Ranges) > maxDownloadRanges ||
		len(saved.Staged) > maxDownloadWorkers {
		return nil, errors.New("下载记录格式无效")
	}
	media, err := saved.Media.register(app.Registry)
	if err != nil {
		return nil, err
	}
	job := &downloadJob{id: id, media: media, title: saved.Title, started: saved.Started,
		state: "paused", upstream: saved.Media, origin: saved.Origin}
	checkpoint := &job.checkpoint
	checkpoint.size, checkpoint.total = saved.Size, saved.Total
	checkpoint.etag, checkpoint.modified = saved.ETag, saved.LastModified
	checkpoint.singleStream, checkpoint.complete = saved.SingleStream, saved.Complete
	checkpoint.verifyPrefix = saved.VerifyPrefix
	checkpoint.manifest, checkpoint.nextSegment = saved.Playlist, saved.NextSegment
	job.done, job.total = saved.Size, saved.Total
	part := app.downloadPartPath(job)
	if info, err := os.Lstat(part); saved.HasPartial || saved.Size > 0 || err == nil && info.Mode().IsRegular() {
		checkpoint.path = part
	}
	if len(saved.Ranges) > 0 {
		job.done = 0
		var start int64
		for _, r := range saved.Ranges {
			if r.End <= start || r.End > saved.Total || r.Written < 0 || r.Written > r.End-start {
				return nil, errors.New("下载分块记录无效")
			}
			checkpoint.ranges = append(checkpoint.ranges, downloadRange{start: start, end: r.End, written: r.Written})
			start = r.End
			job.done += r.Written
		}
		if start != saved.Total {
			return nil, errors.New("下载分块记录不完整")
		}
		if job.done > 0 {
			checkpoint.path = part
		}
	}
	if saved.Playlist != "" {
		job.segments = true
		job.total, job.done = int64(saved.SegmentCount), int64(saved.NextSegment)
		checkpoint.segmentCount = saved.SegmentCount
	}
	stageDir := app.downloadStagePath(job)
	if info, err := os.Lstat(stageDir); err == nil && info.IsDir() {
		checkpoint.stagingDir = stageDir
		checkpoint.stagedSegments = make(map[int]string)
		for i, name := range saved.Staged {
			if i < saved.NextSegment || i >= saved.SegmentCount || filepath.Base(name) != name || !strings.HasPrefix(name, "segment-") {
				continue
			}
			path := filepath.Join(stageDir, name)
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				checkpoint.stagedSegments[i] = path
				job.done++
			}
		}
	}
	return job, nil
}

// Save a quiescent checkpoint, before launching or after joining all workers.
// Signed media URLs and playback headers are private to the local task store.
func (app *App) saveDownload(job *downloadJob) error {
	if app.downloadStore == "" {
		return nil
	}
	checkpoint := &job.checkpoint
	record := savedDownload{Version: 1, Title: job.title, Started: job.started, Media: job.upstream, Origin: job.origin,
		HasPartial: checkpoint.path != "", Size: checkpoint.size, Total: checkpoint.total,
		ETag: checkpoint.etag, LastModified: checkpoint.modified,
		SingleStream: checkpoint.singleStream, VerifyPrefix: checkpoint.verifyPrefix, Complete: checkpoint.complete,
		Playlist: checkpoint.manifest, SegmentCount: checkpoint.segmentCount, NextSegment: checkpoint.nextSegment}
	for _, r := range checkpoint.ranges {
		record.Ranges = append(record.Ranges, savedByteRange{End: r.end, Written: r.written})
	}
	if len(checkpoint.stagedSegments) > 0 {
		record.Staged = make(map[int]string, len(checkpoint.stagedSegments))
		for i, path := range checkpoint.stagedSegments {
			record.Staged[i] = filepath.Base(path)
		}
	}
	temp, err := os.CreateTemp(app.downloadStore, ".task-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = json.NewEncoder(temp).Encode(record)
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), filepath.Join(app.downloadStore, job.id+".json"))
}

func (app *App) removeDownloadRecord(job *downloadJob) error {
	if app.downloadStore == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(app.downloadStore, job.id+".json")); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "无法清理下载记录：", err)
		return errors.New("无法删除下载记录，请检查应用数据目录权限")
	}
	return nil
}

// Called during startup or with downloadMu held.
func (app *App) forgetDownload(job *downloadJob) error {
	if err := app.removeDownloadRecord(job); err != nil {
		return err
	}
	delete(app.downloads, job.id)
	return nil
}

// Only discard a record when its expected file is definitely gone. A new
// task may not have opened a file yet, and a running worker owns its checkpoint.
// Called during startup or with downloadMu held.
func (app *App) removeMissingDownload(job *downloadJob) bool {
	var path string
	switch job.state {
	case "done":
		path = job.path
	case "paused", "error":
		path = job.checkpoint.path
	}
	if path == "" {
		return false
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return false
	}
	if err := job.checkpoint.clearStagedSegments(); err != nil {
		job.errText = "无法清理残留分片，请检查下载目录权限"
		return false
	}
	if err := app.forgetDownload(job); err != nil {
		job.errText = err.Error()
		return false
	}
	return true
}

// Hash the upstream identities and byte ranges, which stay stable across
// loopback ports and registry tokens. Only the fingerprint is persisted.
func (app *App) playlistFingerprint(segments []downloadSegment) (string, error) {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, segment := range segments {
		media := app.Registry.Get(lastSegment(segment.address))
		if media == nil {
			return "", errors.New("视频分片地址已失效")
		}
		var keyURL string
		if segment.key != nil {
			key := app.Registry.Get(lastSegment(segment.key.address))
			if key == nil {
				return "", errors.New("HLS 密钥地址已失效")
			}
			keyURL = key.URL
			if err := encoder.Encode(segment.key.iv); err != nil {
				return "", err
			}
		}
		if err := encoder.Encode([]any{media.URL, media.Transform, segment.sequence, segment.offset, segment.length, keyURL}); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
