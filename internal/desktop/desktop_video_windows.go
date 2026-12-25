//go:build windows

package desktop

import (
	"errors"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"yingshi/internal/native"
	"yingshi/internal/vlc"
)

// This file embeds libVLC's video surface as a child window of the application
// window, so playback happens inside the application instead of a separate
// window.

var (
	videoUser32 = syscall.NewLazyDLL("user32.dll")
	videoKernel = syscall.NewLazyDLL("kernel32.dll")

	procVRegisterClassExW = videoUser32.NewProc("RegisterClassExW")
	procVCreateWindowExW  = videoUser32.NewProc("CreateWindowExW")
	procVDefWindowProcW   = videoUser32.NewProc("DefWindowProcW")
	procVDestroyWindow    = videoUser32.NewProc("DestroyWindow")
	procVPostQuitMessage  = videoUser32.NewProc("PostQuitMessage")
	procVGetMessageW      = videoUser32.NewProc("GetMessageW")
	procVTranslateMessage = videoUser32.NewProc("TranslateMessage")
	procVDispatchMessageW = videoUser32.NewProc("DispatchMessageW")
	procVShowWindow       = videoUser32.NewProc("ShowWindow")
	procVMoveWindow       = videoUser32.NewProc("MoveWindow")
	procVSetWindowPos     = videoUser32.NewProc("SetWindowPos")
	procVSetTimer         = videoUser32.NewProc("SetTimer")
	procVLoadCursorW      = videoUser32.NewProc("LoadCursorW")
	procVGetModuleHandleW = videoKernel.NewProc("GetModuleHandleW")
)

const (
	swHideVideo   = 0
	swShowVideo   = 5
	hwndTop       = 0
	swpNoMove     = 0x0002
	swpNoSize     = 0x0001
	swpNoActivate = 0x0010
)

type videoRect struct{ left, top, right, bottom int32 }
type videoPoint struct{ x, y int32 }

type videoMsg struct {
	hwnd     syscall.Handle
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       videoPoint
	lPrivate uint32
}

type videoWndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     syscall.Handle
	hIcon         syscall.Handle
	hCursor       syscall.Handle
	hbrBackground syscall.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       syscall.Handle
}

type videoState struct {
	mu          sync.Mutex
	hwnd        uintptr
	parent      uintptr
	engine      *vlc.Engine
	starting    bool
	started     chan struct{}
	startErr    error
	bounds      native.Bounds
	boundsSeq   int
	pauseToggle func()
	pipExit     func(int)
	pipSeek     func(int, float64)
	progress    pipClock
}

var embedded = &videoState{}

func (state *videoState) finish(err error) {
	state.mu.Lock()
	state.startErr = err
	state.starting = false
	started := state.started
	state.mu.Unlock()
	close(started)
}

type windowsPlayer struct{}

// NativePlayer returns the embedded Windows libVLC surface.
func NativePlayer() native.Player {
	if !vlc.Available() {
		return nil
	}
	return windowsPlayer{}
}

func (windowsPlayer) Available() bool { return vlc.Available() }

func (windowsPlayer) Load(address string, start float64, multiplier int) error {
	hwnd, err := embedded.ensure()
	if err != nil {
		return err
	}
	embedded.mu.Lock()
	engine := embedded.engine
	embedded.mu.Unlock()
	if engine == nil {
		return errors.New("VLC 播放器未初始化")
	}
	return engine.Play(hwnd, address, start, multiplier)
}

func (windowsPlayer) Stop() error {
	embedded.mu.Lock()
	engine := embedded.engine
	hwnd := embedded.hwnd
	embedded.bounds.Visible, embedded.bounds.PiP = false, false
	embedded.mu.Unlock()
	if hwnd != 0 {
		procShellPostMessageW.Call(hwnd, wmVideoLayout, 0, 0)
	}
	if engine != nil {
		engine.Stop()
	}
	return nil
}

func (windowsPlayer) SetPiPExit(exit func(int)) {
	embedded.mu.Lock()
	embedded.pipExit = exit
	embedded.mu.Unlock()
}

func (windowsPlayer) SetPauseToggle(toggle func()) {
	embedded.mu.Lock()
	embedded.pauseToggle = toggle
	embedded.mu.Unlock()
}

func (windowsPlayer) Pause(paused bool) error {
	if engine := embedded.engineValue(); engine != nil {
		engine.Pause(paused)
	}
	return nil
}

func (windowsPlayer) Seek(position float64) error {
	if engine := embedded.engineValue(); engine != nil {
		engine.Seek(position)
	}
	return nil
}

func (windowsPlayer) SetVolume(volume int) error {
	if engine := embedded.engineValue(); engine != nil {
		engine.SetVolume(volume)
	}
	return nil
}

func (windowsPlayer) SetRate(rate float64) error {
	if engine := embedded.engineValue(); engine != nil {
		engine.SetRate(rate)
	}
	return nil
}

func (windowsPlayer) Audio(action string, value int) (native.AudioState, error) {
	if engine := embedded.engineValue(); engine != nil {
		return engine.Audio(action, value)
	}
	return native.AudioState{}, errors.New("VLC 播放器未初始化")
}

func (windowsPlayer) Bounds(bounds native.Bounds) error {
	embedded.mu.Lock()
	// Requests can arrive out of order while the page scrolls; only the
	// newest rectangle may be applied.
	if bounds.Seq != 0 && bounds.Seq < embedded.boundsSeq {
		embedded.mu.Unlock()
		return nil
	}
	if bounds.Seq != 0 {
		embedded.boundsSeq = bounds.Seq
	}
	embedded.bounds = bounds
	hwnd := embedded.hwnd
	embedded.mu.Unlock()
	if hwnd != 0 {
		procShellPostMessageW.Call(hwnd, wmVideoLayout, 0, 0)
	}
	return nil
}

func (windowsPlayer) State() native.State {
	engine := embedded.engineValue()
	if engine == nil {
		return native.State{Paused: true}
	}
	position, duration, paused, width, height, flags, displayed := engine.State()
	return native.State{Position: position, Duration: duration, Paused: paused, Width: width, Height: height,
		BufferPercent: engine.BufferPercent(), Flags: flags, DisplayedFrames: displayed}
}

func (windowsPlayer) Close() {
	embedded.mu.Lock()
	engine := embedded.engine
	hwnd := embedded.hwnd
	embedded.engine = nil
	embedded.mu.Unlock()
	if engine != nil {
		engine.Close()
	}
	if hwnd != 0 {
		procVDestroyWindow.Call(hwnd)
	}
}

func (state *videoState) engineValue() *vlc.Engine {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.engine
}

func (state *videoState) ensure() (uintptr, error) {
	state.mu.Lock()
	if state.hwnd != 0 {
		hwnd := state.hwnd
		state.mu.Unlock()
		return hwnd, nil
	}
	if state.starting {
		started := state.started
		state.mu.Unlock()
		<-started
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.hwnd, state.startErr
	}
	state.starting = true
	state.started = make(chan struct{})
	started := state.started
	state.mu.Unlock()
	go state.run(started)
	<-started
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.hwnd, state.startErr
}

func (state *videoState) run(started chan struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	parent := findAppWindow()
	if parent == 0 {
		state.finish(errors.New("未找到应用窗口，请重新打开好看视频"))
		return
	}
	engine, err := vlc.NewEngine()
	if err != nil {
		state.finish(err)
		return
	}
	hwnd, err := createChildWindow(parent)
	if err != nil {
		engine.Close()
		state.finish(err)
		return
	}
	state.mu.Lock()
	state.engine = engine
	state.parent = parent
	state.hwnd = hwnd
	bounds := state.bounds
	state.mu.Unlock()

	applyBounds(hwnd, bounds, engine)
	procVSetTimer.Call(hwnd, 1, 1000, 0)
	state.finish(nil)
	videoMessageLoop()
	state.mu.Lock()
	state.hwnd = 0
	state.mu.Unlock()
}

func applyBounds(hwnd uintptr, bounds native.Bounds, engine *vlc.Engine) {
	if !bounds.Visible || engine == nil {
		procVShowWindow.Call(hwnd, swHideVideo)
		setVideoPiP(hwnd, false)
		return
	}
	setVideoPiP(hwnd, bounds.PiP)
	engine.SetCrop(bounds.CropGeometry())
	if pipAttached {
		if pipDisplay.session != bounds.Session {
			resetPiPClock(bounds.Session)
		}
		procVShowWindow.Call(hwnd, 8) // SW_SHOWNA keeps focus in the active application.
		return
	}
	ratio := bounds.Ratio
	if ratio <= 0 {
		ratio = 1
	}
	x, y := bounds.X*ratio, bounds.Y*ratio
	width, height := bounds.Width*ratio, bounds.Height*ratio
	procVShowWindow.Call(hwnd, swShowVideo)
	procVMoveWindow.Call(hwnd, uintptr(int32(x)), uintptr(int32(y)),
		uintptr(int32(width)), uintptr(int32(height)), 1)
	// Keep the surface above the web content.
	procVSetWindowPos.Call(hwnd, hwndTop, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
}

func createChildWindow(parent uintptr) (uintptr, error) {
	hInstance, _, _ := procVGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("YingShiEmbeddedVideo")
	cursor, _, _ := procVLoadCursorW.Call(0, 32512)
	class := videoWndClassEx{
		lpfnWndProc:   childWindowProc,
		hInstance:     syscall.Handle(hInstance),
		hCursor:       syscall.Handle(cursor),
		lpszClassName: className,
	}
	class.cbSize = uint32(unsafe.Sizeof(class))
	if result, _, _ := procVRegisterClassExW.Call(uintptr(unsafe.Pointer(&class))); result == 0 {
		// ERROR_CLASS_ALREADY_EXISTS is fine.
	}
	title, _ := syscall.UTF16PtrFromString("好看视频 · 内置播放器")
	style := uintptr(0x40000000 | 0x10000000 | 0x02000000 | 0x04000000) // WS_CHILD|WS_VISIBLE|WS_CLIPCHILDREN|WS_CLIPSIBLINGS
	hwnd, _, callErr := procVCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)),
		style, 0, 0, 10, 10, parent, 0, hInstance, 0)
	if hwnd == 0 {
		return 0, errors.New("无法创建视频窗口：" + callErr.Error())
	}
	return hwnd, nil
}

func videoMessageLoop() {
	var message videoMsg
	for {
		result, _, _ := procVGetMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		if int32(result) <= 0 {
			return
		}
		procVTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
		procVDispatchMessageW.Call(uintptr(unsafe.Pointer(&message)))
	}
}

func childProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case 0x0002: // WM_DESTROY
		procVPostQuitMessage.Call(0)
		return 0
	case 0x0021: // WM_MOUSEACTIVATE
		// Keep keyboard focus on the web page (Escape, space, F shortcuts).
		return 3 // MA_NOACTIVATE
	case 0x0201: // WM_LBUTTONDOWN
		embedded.mu.Lock()
		toggle := embedded.pauseToggle
		embedded.mu.Unlock()
		// Never block the window message loop while positioning the surface.
		if toggle != nil {
			go toggle()
		}
		return 0
	case wmPiPProgress:
		updatePiPClock()
		return 0
	case wmVideoLayout, 0x0113: // WM_TIMER
		embedded.mu.Lock()
		hwndValue := embedded.hwnd
		bounds := embedded.bounds
		embedded.mu.Unlock()
		if hwndValue != 0 {
			applyBounds(hwndValue, bounds, embedded.engineValue())
		}
		return 0
	}
	result, _, _ := procVDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return result
}

var childWindowProc = syscall.NewCallback(childProc)

// findAppWindow waits for the application window that hosts the video surface.
func findAppWindow() uintptr {
	for attempt := 0; attempt < 20; attempt++ {
		if hwnd := shellHwnd(); hwnd != 0 {
			return hwnd
		}
		time.Sleep(250 * time.Millisecond)
	}
	return 0
}
