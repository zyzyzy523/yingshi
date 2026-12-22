//go:build windows

// Package vlc binds the bundled libVLC runtime on Windows.
//
// The integration uses pure Go syscall bindings so the Windows binary can be
// cross-compiled without a C toolchain. It must be validated on Windows.
package vlc

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"yingshi/internal/apppaths"
	"yingshi/internal/native"
)

var (
	kernel32            = syscall.NewLazyDLL("kernel32.dll")
	procSetDllDirectory = kernel32.NewProc("SetDllDirectoryW")
)

var (
	vlcEndFlag       atomic.Uint32
	vlcErrorFlag     atomic.Uint32
	vlcBufferPercent atomic.Uint32
)

// eventCallback receives libvlc events; libvlc_event_t starts with its type.
var eventCallback = syscall.NewCallback(func(event uintptr, opaque uintptr) uintptr {
	if event == 0 {
		return 0
	}
	switch *(*int32)(unsafe.Pointer(event)) {
	case 259: // libvlc_MediaPlayerBuffering; the union holds float new_cache
		percent := *(*float32)(unsafe.Add(unsafe.Pointer(event), 16))
		if percent >= 0 && percent <= 100 {
			vlcBufferPercent.Store(uint32(percent))
		}
	case 260: // libvlc_MediaPlayerPlaying
		vlcBufferPercent.Store(100)
	case 265: // libvlc_MediaPlayerEndReached
		vlcEndFlag.Store(1)
		vlcBufferPercent.Store(100)
	case 266: // libvlc_MediaPlayerEncounteredError
		vlcErrorFlag.Store(1)
		vlcBufferPercent.Store(100)
	}
	return 0
})

// Available reports whether the bundled VLC runtime is present.
func Available() bool {
	info, err := os.Stat(filepath.Join(apppaths.ResourceRoot, "runtime", "vlc", "libvlc.dll"))
	return err == nil && info.Mode().IsRegular()
}

// Engine owns one libVLC instance and its current media player.
type Engine struct {
	library  *library
	instance uintptr

	mu    sync.Mutex
	media uintptr
	mp    uintptr
	crop  string
}

// NewEngine initializes libVLC.
func NewEngine() (*Engine, error) {
	library, err := loadLibrary()
	if err != nil {
		return nil, err
	}
	instance, err := library.newInstance()
	if err != nil {
		return nil, err
	}
	return &Engine{library: library, instance: instance}, nil
}

// Play renders address into hwnd, replacing the current media.
func (engine *Engine) Play(hwnd uintptr, address string, start float64, multiplier int) error {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	engine.stopLocked()
	vlcEndFlag.Store(0)
	vlcErrorFlag.Store(0)
	mrl, err := syscall.BytePtrFromString(address)
	if err != nil {
		return err
	}
	media, _, _ := engine.library.mediaNewLocation.Call(engine.instance, uintptr(unsafe.Pointer(mrl)))
	runtime.KeepAlive(mrl)
	if media == 0 {
		return errors.New("VLC 无法打开此地址")
	}
	engine.media = media
	for _, option := range native.MediaOptions(multiplier) {
		arg, _ := syscall.BytePtrFromString(option)
		engine.library.mediaAddOption.Call(media, uintptr(unsafe.Pointer(arg)))
		runtime.KeepAlive(arg)
	}
	mp, _, _ := engine.library.mediaPlayerNewFromMedia.Call(media)
	if mp == 0 {
		return errors.New("VLC 无法创建播放器")
	}
	engine.mp = mp
	engine.library.mediaPlayerSetHwnd.Call(mp, hwnd)
	engine.applyCropLocked()
	if manager, _, _ := engine.library.mediaPlayerEventManager.Call(mp); manager != 0 {
		for _, eventType := range []uintptr{259, 260, 265, 266} {
			engine.library.eventAttach.Call(manager, eventType, eventCallback, 0)
		}
	}

	vlcBufferPercent.Store(0)
	if code, _, _ := engine.library.mediaPlayerPlay.Call(mp); int32(code) < 0 {
		return errors.New("VLC 无法播放此地址")
	}
	if start > 0 {
		engine.library.mediaPlayerSetTime.Call(mp, uintptr(int64(start*1000)))
	}
	return nil
}

// SetCrop keeps the output surface inside the player, including after a resize.
func (engine *Engine) SetCrop(geometry string) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.crop != geometry {
		engine.crop = geometry
		engine.applyCropLocked()
	}
}
func (engine *Engine) applyCropLocked() {
	if engine.mp == 0 {
		return
	}
	value, err := syscall.BytePtrFromString(engine.crop)
	if err != nil {
		return
	}
	engine.library.videoSetCrop.Call(engine.mp, uintptr(unsafe.Pointer(value)))
	runtime.KeepAlive(value)
}

// Pause pauses or resumes playback.
func (engine *Engine) Pause(paused bool) {
	engine.mu.Lock()
	mp := engine.mp
	engine.mu.Unlock()
	if mp == 0 {
		return
	}
	value := uintptr(0)
	if paused {
		value = 1
	}
	engine.library.mediaPlayerSetPause.Call(mp, value)
}

// Seek jumps to a position in seconds.
func (engine *Engine) Seek(position float64) {
	engine.mu.Lock()
	mp := engine.mp
	engine.mu.Unlock()
	if mp == 0 || position < 0 {
		return
	}
	engine.library.mediaPlayerSetTime.Call(mp, uintptr(int64(position*1000)))
}

// SetVolume changes audio volume (0-100).
func (engine *Engine) SetVolume(volume int) {
	engine.mu.Lock()
	mp := engine.mp
	engine.mu.Unlock()
	if mp == 0 {
		return
	}
	engine.library.audioSetVolume.Call(mp, uintptr(volume))
}

// SetRate changes playback speed.
func (engine *Engine) SetRate(rate float64) {
	engine.mu.Lock()
	mp := engine.mp
	engine.mu.Unlock()
	if mp == 0 || rate <= 0 {
		return
	}
	engine.library.mediaPlayerSetRate.Call(mp, uintptr(math.Float32bits(float32(rate))))
}

// trackDescription mirrors libvlc_track_description_t. VLC owns the list.
type trackDescription struct {
	id   int32
	name *byte
	next *trackDescription
}

func (engine *Engine) Audio(action string, value int) (native.AudioState, error) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	mp, lib := engine.mp, engine.library
	if mp == 0 {
		return native.AudioState{}, errors.New("播放器尚未就绪")
	}
	var code uintptr
	switch action {
	case "track":
		code, _, _ = lib.audioSetTrack.Call(mp, uintptr(value))
	case "channel":
		code, _, _ = lib.audioSetChannel.Call(mp, uintptr(value))
	}
	if int32(code) != 0 {
		return native.AudioState{}, errors.New("音频尚未就绪或不支持此选项")
	}
	track, _, _ := lib.audioGetTrack.Call(mp)
	channel, _, _ := lib.audioGetChannel.Call(mp)
	state := native.AudioState{Track: int(int32(track)), Channel: int(int32(channel))}
	head, _, _ := lib.audioTracks.Call(mp)
	if head != 0 {
		defer lib.freeTracks.Call(head)
		for item := (*trackDescription)(uintptrToPointer(head)); item != nil; item = item.next {
			if item.id >= 0 {
				state.Tracks = append(state.Tracks, native.AudioTrack{ID: int(item.id), Name: cString(item.name)})
			}
		}
	}
	return state, nil
}

// mediaStats mirrors libvlc_media_stats_t in the bundled VLC 3 runtime.
type mediaStats struct {
	readBytes                                               int32
	inputBitrate                                            float32
	demuxBytes                                              int32
	demuxBitrate                                            float32
	corrupted, discontinuities, decodedVideo, decodedAudio  int32
	displayedPictures, lostPictures, playedAudio, lostAudio int32
	sentPackets, sentBytes                                  int32
	sendBitrate                                             float32
}

// State returns the current playback snapshot. Flags: 1 error, 2 ended,
// 4 buffering.
func (engine *Engine) State() (position, duration float64, paused bool, width, height int, flags, displayed int) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	mp := engine.mp
	displayed = -1
	var stats mediaStats
	if engine.media != 0 {
		if ok, _, _ := engine.library.mediaStats.Call(engine.media, uintptr(unsafe.Pointer(&stats))); int32(ok) != 0 {
			displayed = int(stats.displayedPictures)
		}
	}
	paused = true
	if mp != 0 {
		if current, _, _ := engine.library.mediaPlayerGetTime.Call(mp); int64(current) > 0 {
			position = float64(int64(current)) / 1000
		}
		if length, _, _ := engine.library.mediaPlayerGetLength.Call(mp); int64(length) > 0 {
			duration = float64(int64(length)) / 1000
		}
		if playing, _, _ := engine.library.mediaPlayerIsPlaying.Call(mp); playing != 0 {
			paused = false
		}
		if engine.library.videoGetSize != nil {
			var w, h uint32
			engine.library.videoGetSize.Call(mp, 0, uintptr(unsafe.Pointer(&w)), uintptr(unsafe.Pointer(&h)))
			width, height = int(w), int(h)
		}
	}
	if vlcErrorFlag.Swap(0) != 0 {
		flags |= 1
	}
	if vlcEndFlag.Swap(0) != 0 {
		flags |= 2
	}
	if vlcBufferPercent.Load() < 100 {
		flags |= 4
	}
	return
}

// BufferPercent reports how much of the current buffer is filled (0-100).
func (engine *Engine) BufferPercent() int {
	return int(vlcBufferPercent.Load())
}

// Stop ends playback and releases the media.
func (engine *Engine) Stop() {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	engine.stopLocked()
}

func (engine *Engine) stopLocked() {
	vlcBufferPercent.Store(100)
	if engine.mp != 0 {
		engine.library.mediaPlayerStop.Call(engine.mp)
		engine.library.mediaPlayerRelease.Call(engine.mp)
		engine.mp = 0
	}
	if engine.media != 0 {
		engine.library.mediaRelease.Call(engine.media)
		engine.media = 0
	}
}

// Close releases everything.
func (engine *Engine) Close() {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	engine.stopLocked()
	if engine.instance != 0 {
		engine.library.release.Call(engine.instance)
		engine.instance = 0
	}
}

// library holds the lazily resolved libVLC exports.
type library struct {
	dll                     *syscall.LazyDLL
	new                     *syscall.LazyProc
	release                 *syscall.LazyProc
	mediaStats              *syscall.LazyProc
	mediaAddOption          *syscall.LazyProc
	audioTracks             *syscall.LazyProc
	freeTracks              *syscall.LazyProc
	audioSetTrack           *syscall.LazyProc
	audioGetTrack           *syscall.LazyProc
	audioSetChannel         *syscall.LazyProc
	audioGetChannel         *syscall.LazyProc
	mediaNewLocation        *syscall.LazyProc
	mediaRelease            *syscall.LazyProc
	mediaPlayerNewFromMedia *syscall.LazyProc
	mediaPlayerSetHwnd      *syscall.LazyProc
	mediaPlayerPlay         *syscall.LazyProc
	mediaPlayerPause        *syscall.LazyProc
	mediaPlayerSetPause     *syscall.LazyProc
	mediaPlayerSetTime      *syscall.LazyProc
	mediaPlayerGetTime      *syscall.LazyProc
	mediaPlayerGetLength    *syscall.LazyProc
	mediaPlayerIsPlaying    *syscall.LazyProc
	mediaPlayerStop         *syscall.LazyProc
	mediaPlayerRelease      *syscall.LazyProc
	mediaPlayerSetRate      *syscall.LazyProc
	mediaPlayerEventManager *syscall.LazyProc
	eventAttach             *syscall.LazyProc
	audioSetVolume          *syscall.LazyProc
	videoGetSize            *syscall.LazyProc
	videoSetCrop            *syscall.LazyProc
	errmsg                  *syscall.LazyProc
	base                    string
}

func loadLibrary() (*library, error) {
	base := filepath.Join(apppaths.ResourceRoot, "runtime", "vlc")
	path := filepath.Join(base, "libvlc.dll")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("未找到内置 VLC 播放器")
	}
	// libvlc.dll depends on libvlccore.dll in the same directory.
	directory, _ := syscall.UTF16PtrFromString(base)
	procSetDllDirectory.Call(uintptr(unsafe.Pointer(directory)))
	runtime.KeepAlive(directory)
	dll := syscall.NewLazyDLL(path)
	if err := dll.Load(); err != nil {
		return nil, fmt.Errorf("VLC 运行库加载失败：%w", err)
	}
	library := &library{
		dll: dll,
		new: dll.NewProc("libvlc_new"), release: dll.NewProc("libvlc_release"),
		mediaStats:              dll.NewProc("libvlc_media_get_stats"),
		mediaAddOption:          dll.NewProc("libvlc_media_add_option"),
		audioTracks:             dll.NewProc("libvlc_audio_get_track_description"),
		freeTracks:              dll.NewProc("libvlc_track_description_list_release"),
		audioSetTrack:           dll.NewProc("libvlc_audio_set_track"),
		audioGetTrack:           dll.NewProc("libvlc_audio_get_track"),
		audioSetChannel:         dll.NewProc("libvlc_audio_set_channel"),
		audioGetChannel:         dll.NewProc("libvlc_audio_get_channel"),
		mediaNewLocation:        dll.NewProc("libvlc_media_new_location"),
		mediaRelease:            dll.NewProc("libvlc_media_release"),
		mediaPlayerNewFromMedia: dll.NewProc("libvlc_media_player_new_from_media"),
		mediaPlayerSetHwnd:      dll.NewProc("libvlc_media_player_set_hwnd"),
		mediaPlayerPlay:         dll.NewProc("libvlc_media_player_play"),
		mediaPlayerPause:        dll.NewProc("libvlc_media_player_pause"),
		mediaPlayerSetPause:     dll.NewProc("libvlc_media_player_set_pause"),
		mediaPlayerSetTime:      dll.NewProc("libvlc_media_player_set_time"),
		mediaPlayerGetTime:      dll.NewProc("libvlc_media_player_get_time"),
		mediaPlayerGetLength:    dll.NewProc("libvlc_media_player_get_length"),
		mediaPlayerIsPlaying:    dll.NewProc("libvlc_media_player_is_playing"),
		mediaPlayerStop:         dll.NewProc("libvlc_media_player_stop"),
		mediaPlayerRelease:      dll.NewProc("libvlc_media_player_release"),
		mediaPlayerSetRate:      dll.NewProc("libvlc_media_player_set_rate"),
		mediaPlayerEventManager: dll.NewProc("libvlc_media_player_event_manager"),
		eventAttach:             dll.NewProc("libvlc_event_attach"),
		videoSetCrop:            dll.NewProc("libvlc_video_set_crop_geometry"),
		audioSetVolume:          dll.NewProc("libvlc_audio_set_volume"),
		errmsg:                  dll.NewProc("libvlc_errmsg"),
		base:                    base,
	}
	if proc := dll.NewProc("libvlc_video_get_size"); proc.Find() == nil {
		library.videoGetSize = proc
	}
	return library, nil
}

func (l *library) newInstance() (uintptr, error) {
	// The local proxy already buffers reads. Avoid waiting two seconds before first output.
	args := []string{"--no-video-title-show", "--quiet", "--network-caching=600"}
	if os.Getenv("YINGSHI_RENDER") == "software" {
		// D3D11 software compatibility mode: decode without a GPU decoder.
		args = append(args, "--avcodec-hw=none")
	}
	pointers := make([]*byte, 0, len(args))
	for _, argument := range args {
		value, err := syscall.BytePtrFromString(argument)
		if err != nil {
			return 0, err
		}
		pointers = append(pointers, value)
	}
	instance, _, _ := l.new.Call(uintptr(len(pointers)), uintptr(unsafe.Pointer(&pointers[0])))
	runtime.KeepAlive(pointers)
	if instance == 0 {
		return 0, fmt.Errorf("VLC 初始化失败：%s", l.lastError())
	}
	return instance, nil
}

func (l *library) lastError() string {
	message, _, _ := l.errmsg.Call()
	if message == 0 {
		return "未知错误"
	}
	return cString((*byte)(uintptrToPointer(message)))
}

func uintptrToPointer(value uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&value))
}

func cString(ptr *byte) string {
	if ptr == nil {
		return ""
	}
	length := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(ptr), length)) != 0 {
		length++
	}
	return string(unsafe.Slice(ptr, length))
}
