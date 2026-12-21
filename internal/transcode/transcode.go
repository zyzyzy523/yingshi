// Package transcode runs ffmpeg compatibility HLS jobs for browsers.
package transcode

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"yingshi/internal/sysproc"
)

const (
	segmentSeconds = 6
	vodWindow      = 8
)

var profiles = map[string][]string{
	"h264": {"-c:v", "libx264", "-preset", "ultrafast", "-crf", "21"},
	"hevc": {"-c:v", "libx265", "-preset", "ultrafast", "-crf", "24", "-x265-params", "log-level=error"},
}

// Error carries the HTTP status the HLS endpoint should answer with.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// StatusCode is the HTTP status for this transcode failure.
func (e *Error) StatusCode() int { return e.Status }

// Job is one running compatibility transcode.
type Job struct {
	proc       *exec.Cmd
	done       chan struct{}
	dir        string
	log        *os.File
	touch      time.Time
	lock       sync.Mutex
	duration   float64
	vod        bool
	codec      string
	generation int
	input      string
	begin      int
	end        int
}

// Manager owns the active transcode jobs.
type Manager struct {
	mu      sync.Mutex
	jobs    map[string]*Job
	workDir string
	port    int
}

// NewManager creates an empty job table.
func NewManager(workDir string, port int) *Manager {
	return &Manager{jobs: map[string]*Job{}, workDir: workDir, port: port}
}

// SetPort updates the loopback port used as ffmpeg input.
func (manager *Manager) SetPort(port int) {
	manager.mu.Lock()
	manager.port = port
	manager.mu.Unlock()
}

func (manager *Manager) input(key string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/media/%s", manager.port, key)
}

func encoderCommand() []string {
	return []string{"ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "warning", "-y"}
}

func terminate(job *Job) {
	if job.proc == nil || job.proc.Process == nil {
		return
	}
	select {
	case <-job.done:
		return
	default:
	}
	if err := job.proc.Process.Signal(os.Interrupt); err != nil {
		// Windows cannot deliver Interrupt; terminate right away.
		_ = job.proc.Process.Kill()
	}
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		_ = job.proc.Process.Kill()
		<-job.done
	}
}

func (manager *Manager) startProcess(job *Job, args []string) error {
	command := exec.Command(args[0], args[1:]...)
	command.Stdout = nil
	command.Stderr = job.log
	if err := sysproc.Start(command); err != nil {
		return err
	}
	job.proc = command
	job.done = make(chan struct{})
	go func(command *exec.Cmd, done chan struct{}) {
		_ = command.Wait()
		close(done)
	}(command, job.done)
	return nil
}

func (manager *Manager) startVODWindow(job *Job, index int) error {
	terminate(job)
	start := float64(index * segmentSeconds)
	length := math.Min(job.duration-start, float64(vodWindow*segmentSeconds))
	if length <= 0 {
		length = float64(segmentSeconds)
	}
	args := encoderCommand()
	if start > 0 {
		args = append(args, "-ss", formatFloat(start))
	}
	args = append(args, "-i", job.input, "-t", formatFloat(length), "-map", "0:v:0", "-map", "0:a:0?", "-sn")
	args = append(args, profiles[job.codec]...)
	args = append(args,
		"-pix_fmt", "yuv420p",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSeconds),
		"-c:a", "aac", "-b:a", "192k", "-output_ts_offset", formatFloat(start),
		"-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file", "-start_number", strconv.Itoa(index),
		"-hls_segment_filename", filepath.Join(job.dir, "seg%06d.ts"), filepath.Join(job.dir, "worker.m3u8"),
	)
	job.generation++
	job.begin = index
	job.end = index + int(math.Ceil(length/float64(segmentSeconds)))
	return manager.startProcess(job, args)
}

func formatFloat(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) }

func vodManifest(duration float64) []byte {
	count := int(math.Ceil(duration / float64(segmentSeconds)))
	lines := []string{"#EXTM3U", "#EXT-X-VERSION:3", fmt.Sprintf("#EXT-X-TARGETDURATION:%d", segmentSeconds),
		"#EXT-X-MEDIA-SEQUENCE:0", "#EXT-X-PLAYLIST-TYPE:VOD", "#EXT-X-INDEPENDENT-SEGMENTS"}
	for index := 0; index < count; index++ {
		length := math.Min(float64(segmentSeconds), duration-float64(index*segmentSeconds))
		lines = append(lines, fmt.Sprintf("#EXTINF:%.6f,", length), fmt.Sprintf("seg%06d.ts", index))
	}
	lines = append(lines, "#EXT-X-ENDLIST", "")
	return []byte(strings.Join(lines, "\n"))
}

// Start launches a transcode job and returns the HLS route.
func (manager *Manager) Start(mediaKey string, duration float64, vod bool, codec string, seek float64) (map[string]any, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, errors.New("未安装 ffmpeg")
	}
	if _, ok := profiles[codec]; !ok {
		return nil, errors.New("不支持的兼容播放编码")
	}
	if duration > 24*3600 {
		return nil, errors.New("点播时长超过 24 小时")
	}
	if math.IsNaN(seek) || math.IsInf(seek, 0) || seek < 0 || (vod && seek >= duration) {
		return nil, errors.New("播放位置无效")
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for key := range manager.jobs {
		manager.stopLocked(key)
	}
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return nil, err
	}
	jid := hex.EncodeToString(buffer)
	folder := filepath.Join(manager.workDir, jid)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(filepath.Join(folder, "ffmpeg.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		os.RemoveAll(folder)
		return nil, err
	}
	job := &Job{
		dir: folder, log: log, touch: time.Now(), duration: duration, vod: vod, codec: codec,
		input: manager.input(mediaKey),
	}
	manager.jobs[jid] = job
	fail := func(err error) (map[string]any, error) {
		manager.stopLocked(jid)
		return nil, err
	}
	if vod {
		if err := manager.startVODWindow(job, int(seek/float64(segmentSeconds))); err != nil {
			return fail(err)
		}
	} else {
		args := encoderCommand()
		args = append(args, "-re", "-i", job.input, "-map", "0:v:0", "-map", "0:a:0?", "-sn")
		args = append(args, profiles[codec]...)
		args = append(args, "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "192k",
			"-f", "hls", "-hls_time", "3", "-hls_list_size", "8",
			"-hls_flags", "delete_segments+independent_segments",
			"-hls_segment_filename", filepath.Join(folder, "seg%06d.ts"), filepath.Join(folder, "index.m3u8"))
		if err := manager.startProcess(job, args); err != nil {
			return fail(err)
		}
	}
	return map[string]any{"url": "/hls/" + jid + "/index.m3u8", "job": jid, "duration": duration, "vod": vod}, nil
}

// Touch marks a job as recently used.
func (manager *Manager) Touch(jid string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if job, ok := manager.jobs[jid]; ok {
		job.touch = time.Now()
	}
}

// Stop terminates a job.
func (manager *Manager) Stop(jid string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.stopLocked(jid)
}

func (manager *Manager) stopLocked(jid string) {
	job, ok := manager.jobs[jid]
	if !ok {
		return
	}
	delete(manager.jobs, jid)
	job.lock.Lock()
	terminate(job)
	job.lock.Unlock()
	job.log.Close()
	os.RemoveAll(job.dir)
}

// Reap stops idle jobs periodically.
func (manager *Manager) Reap(stop <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			manager.mu.Lock()
			for key, job := range manager.jobs {
				if time.Since(job.touch) > 90*time.Second {
					manager.stopLocked(key)
				}
			}
			manager.mu.Unlock()
		}
	}
}

// Cleanup stops every job.
func (manager *Manager) Cleanup() {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for key := range manager.jobs {
		manager.stopLocked(key)
	}
}

// HLS serves generated playlists and segments.
func (manager *Manager) HLS(jid, name string) ([]byte, string, error) {
	manager.mu.Lock()
	job, ok := manager.jobs[jid]
	if ok {
		job.touch = time.Now()
	}
	manager.mu.Unlock()
	if !ok {
		return nil, "", &Error{Status: 404, Message: "转码已结束"}
	}
	if job.vod {
		if name == "index.m3u8" {
			return vodManifest(job.duration), "application/vnd.apple.mpegurl", nil
		}
		index, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "seg"), ".ts"))
		if err != nil {
			return nil, "", &Error{Status: 404, Message: "Not found"}
		}
		body, err := manager.vodSegment(jid, job, index)
		if err != nil {
			return nil, "", err
		}
		return body, "video/mp2t", nil
	}
	path := filepath.Join(job.dir, name)
	raw, err := os.ReadFile(path)
	if err != nil {
		select {
		case <-job.done:
			return nil, "", &Error{Status: 502, Message: "转码失败，请检查源地址或切换线路"}
		default:
		}
		return nil, "", &Error{Status: 404, Message: "视频转码准备中"}
	}
	mime := "video/mp2t"
	if strings.HasSuffix(name, ".m3u8") {
		mime = "application/vnd.apple.mpegurl"
	}
	return raw, mime, nil
}

func (manager *Manager) vodSegment(jid string, job *Job, index int) ([]byte, error) {
	if index < 0 || index >= int(math.Ceil(job.duration/float64(segmentSeconds))) {
		return nil, &Error{Status: 409, Message: "播放位置超出整集范围"}
	}
	path := filepath.Join(job.dir, fmt.Sprintf("seg%06d.ts", index))
	job.lock.Lock()
	if raw, err := os.ReadFile(path); err == nil {
		touch(path)
		job.lock.Unlock()
		return raw, nil
	}
	if !(job.begin <= index && index < job.end) {
		if err := manager.startVODWindow(job, index); err != nil {
			job.lock.Unlock()
			return nil, &Error{Status: 409, Message: "该位置转码失败或源视频无法跳转，请重新解析"}
		}
	}
	generation := job.generation
	job.lock.Unlock()
	deadline := time.Now().Add(55 * time.Second)
	for time.Now().Before(deadline) {
		manager.mu.Lock()
		current := manager.jobs[jid]
		manager.mu.Unlock()
		if current != job {
			return nil, &Error{Status: 409, Message: "播放位置已改变"}
		}
		job.lock.Lock()
		if generation != job.generation {
			job.lock.Unlock()
			return nil, &Error{Status: 409, Message: "播放位置已改变"}
		}
		if raw, err := os.ReadFile(path); err == nil {
			touch(path)
			entries, _ := filepath.Glob(filepath.Join(job.dir, "seg*.ts"))
			sort.Slice(entries, func(left, right int) bool {
				leftInfo, _ := os.Stat(entries[left])
				rightInfo, _ := os.Stat(entries[right])
				if leftInfo == nil || rightInfo == nil {
					return false
				}
				return leftInfo.ModTime().Before(rightInfo.ModTime())
			})
			removable := []string{}
			for _, entry := range entries {
				base := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(entry), "seg"), ".ts")
				number, err := strconv.Atoi(base)
				if err == nil && !(job.begin <= number && number < job.end) {
					removable = append(removable, entry)
				}
			}
			if excess := len(entries) - 24; excess > 0 {
				for _, old := range removable {
					if excess <= 0 {
						break
					}
					os.Remove(old)
					excess--
				}
			}
			job.lock.Unlock()
			return raw, nil
		}
		select {
		case <-job.done:
			job.lock.Unlock()
			return nil, &Error{Status: 409, Message: "该位置转码失败或源视频无法跳转，请重新解析"}
		default:
		}
		job.lock.Unlock()
		time.Sleep(150 * time.Millisecond)
	}
	return nil, &Error{Status: 503, Message: "该位置的视频转码准备超时，请稍后重试"}
}

func touch(path string) {
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}
