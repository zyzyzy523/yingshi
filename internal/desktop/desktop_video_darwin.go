//go:build darwin

package desktop

/*
#cgo darwin LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
int YingshiVLCInit(const char* libraryPath, const char* pluginPath);
void YingshiVLCPlay(const char* url, const char* cache, const char* prefetch, const char* adaptive);
typedef struct VLCTrack { int id; char *name; struct VLCTrack *next; } VLCTrack;
int YingshiVLCAudio(int action, int value, int *track, int *channel, VLCTrack **list);
void YingshiVLCFreeTracks(VLCTrack *list);
void YingshiVLCStop(void);
void YingshiVLCPause(int paused);
void YingshiVLCSeek(long long positionMs);
void YingshiVLCSetVolume(int volume);
void YingshiVLCSetRate(float rate);
void YingshiVLCGetState(double* position, double* duration, int* paused, int* width, int* height, int* displayed);
int YingshiVLCTakeFlags(int *percent);
void YingshiVideoBounds(double x, double y, double width, double height, int visible, int loading, int pip, int session, const char *crop);
void YingshiPiPProgress(int session, double position, double duration);
*/
import "C"

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"yingshi/internal/apppaths"
	"yingshi/internal/native"
)

type darwinPlayer struct {
	initialized bool
	boundsMu    sync.Mutex
	boundsSeq   int
}

func vlcPaths() (string, string, bool) {
	base := filepath.Join(apppaths.ResourceRoot, "runtime", "vlc-macos")
	library := filepath.Join(base, "lib", "libvlc.dylib")
	plugins := filepath.Join(base, "plugins")
	if info, err := os.Stat(library); err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	return library, plugins, true
}

// NativePlayer returns the embedded libVLC surface, or nil when VLC is not
// bundled. It satisfies native.Player.
func NativePlayer() native.Player {
	if _, _, ok := vlcPaths(); !ok {
		return nil
	}
	return &darwinPlayer{}
}

func (player *darwinPlayer) ensure() error {
	if player.initialized {
		return nil
	}
	library, plugins, ok := vlcPaths()
	if !ok {
		return errors.New("未找到内置 VLC 播放器")
	}
	cLibrary := C.CString(library)
	cPlugins := C.CString(plugins)
	defer C.free(unsafe.Pointer(cLibrary))
	defer C.free(unsafe.Pointer(cPlugins))
	if C.YingshiVLCInit(cLibrary, cPlugins) == 0 {
		return errors.New("VLC 初始化失败")
	}
	player.initialized = true
	return nil
}

func (player *darwinPlayer) Available() bool {
	_, _, ok := vlcPaths()
	return ok
}

func (player *darwinPlayer) Load(address string, start float64, multiplier int) error {
	if err := player.ensure(); err != nil {
		return err
	}
	cAddress := C.CString(address)
	defer C.free(unsafe.Pointer(cAddress))
	options := native.MediaOptions(multiplier)
	cache, prefetch := C.CString(options[0]), C.CString(options[1])
	defer C.free(unsafe.Pointer(cache))
	defer C.free(unsafe.Pointer(prefetch))
	adaptive := C.CString(options[2])
	defer C.free(unsafe.Pointer(adaptive))
	C.YingshiVLCPlay(cAddress, cache, prefetch, adaptive)
	if start > 0 {
		return player.Seek(start)
	}
	return nil
}

func (player *darwinPlayer) Stop() error {
	C.YingshiVLCStop()
	return nil
}

func (player *darwinPlayer) Pause(paused bool) error {
	value := C.int(0)
	if paused {
		value = 1
	}
	C.YingshiVLCPause(value)
	return nil
}

func (player *darwinPlayer) Seek(position float64) error {
	C.YingshiVLCSeek(C.longlong(position * 1000))
	return nil
}

func (player *darwinPlayer) SetVolume(volume int) error {
	C.YingshiVLCSetVolume(C.int(volume))
	return nil
}

func (player *darwinPlayer) SetRate(rate float64) error {
	C.YingshiVLCSetRate(C.float(rate))
	return nil
}

func (player *darwinPlayer) Audio(action string, value int) (native.AudioState, error) {
	var track, channel C.int
	var list *C.VLCTrack
	op := map[string]C.int{"track": 1, "channel": 2}[action]
	if C.YingshiVLCAudio(op, C.int(value), &track, &channel, &list) != 0 {
		return native.AudioState{}, errors.New("音频尚未就绪或不支持此选项")
	}
	defer C.YingshiVLCFreeTracks(list)
	state := native.AudioState{Track: int(track), Channel: int(channel)}
	for item := list; item != nil; item = item.next {
		if item.id >= 0 {
			state.Tracks = append(state.Tracks, native.AudioTrack{ID: int(item.id), Name: C.GoString(item.name)})
		}
	}
	return state, nil
}

func (player *darwinPlayer) Bounds(bounds native.Bounds) error {
	player.boundsMu.Lock()
	defer player.boundsMu.Unlock()
	if bounds.Seq > 0 && bounds.Seq < player.boundsSeq {
		return nil
	}
	player.boundsSeq = bounds.Seq
	visible := C.int(0)
	if bounds.Visible {
		visible = 1
	}
	loading := C.int(0)
	if bounds.Loading {
		loading = 1
	}
	pip := C.int(0)
	if bounds.PiP {
		pip = 1
	}
	crop := C.CString(bounds.CropGeometry())
	defer C.free(unsafe.Pointer(crop))
	C.YingshiVideoBounds(C.double(bounds.X), C.double(bounds.Y), C.double(bounds.Width), C.double(bounds.Height), visible, loading, pip, C.int(bounds.Session), crop)
	return nil
}

func (player *darwinPlayer) SetPiPProgress(session int, position, duration float64) {
	C.YingshiPiPProgress(C.int(session), C.double(position), C.double(duration))
}

func (player *darwinPlayer) State() native.State {
	var position, duration C.double
	var paused, width, height, displayed C.int
	C.YingshiVLCGetState(&position, &duration, &paused, &width, &height, &displayed)
	var percent C.int
	flags := int(C.YingshiVLCTakeFlags(&percent))
	return native.State{
		Position: float64(position), Duration: float64(duration),
		Paused: paused != 0, Width: int(width), Height: int(height),
		DisplayedFrames: int(displayed), Flags: flags, BufferPercent: int(percent),
	}
}

func (player *darwinPlayer) Close() { C.YingshiVLCStop() }
