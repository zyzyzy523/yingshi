//go:build windows

package desktop

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"

	"yingshi/internal/apppaths"
)

// The Windows shell is a native Win32 window hosting WebView2. Unlike the old
// Edge --app approach, the application owns its window: it can go real
// fullscreen, host the libVLC video surface directly and exits when closed.

var (
	shellUser32               = syscall.NewLazyDLL("user32.dll")
	shellKernel               = syscall.NewLazyDLL("kernel32.dll")
	shellOle32                = syscall.NewLazyDLL("ole32.dll")
	shellGdi32                = syscall.NewLazyDLL("gdi32.dll")
	shellDwm                  = syscall.NewLazyDLL("dwmapi.dll")
	procDwmSetWindowAttribute = shellDwm.NewProc("DwmSetWindowAttribute")

	procShellRegisterClassExW = shellUser32.NewProc("RegisterClassExW")
	procShellCreateWindowExW  = shellUser32.NewProc("CreateWindowExW")
	procShellDefWindowProcW   = shellUser32.NewProc("DefWindowProcW")
	procShellDestroyWindow    = shellUser32.NewProc("DestroyWindow")
	procShellPostQuitMessage  = shellUser32.NewProc("PostQuitMessage")
	procShellGetMessageW      = shellUser32.NewProc("GetMessageW")
	procShellTranslateMessage = shellUser32.NewProc("TranslateMessage")
	procShellDispatchMessageW = shellUser32.NewProc("DispatchMessageW")
	procShellShowWindow       = shellUser32.NewProc("ShowWindow")
	procShellUpdateWindow     = shellUser32.NewProc("UpdateWindow")
	procShellPostMessageW     = shellUser32.NewProc("PostMessageW")
	procShellGetWindowLongPtr = shellUser32.NewProc("GetWindowLongPtrW")
	procShellSetWindowLongPtr = shellUser32.NewProc("SetWindowLongPtrW")
	procShellSetWindowPos     = shellUser32.NewProc("SetWindowPos")
	procShellGetWindowRect    = shellUser32.NewProc("GetWindowRect")
	procShellGetClientRect    = shellUser32.NewProc("GetClientRect")
	procShellMonitorFromWin   = shellUser32.NewProc("MonitorFromWindow")
	procShellGetMonitorInfoW  = shellUser32.NewProc("GetMonitorInfoW")
	procShellLoadCursorW      = shellUser32.NewProc("LoadCursorW")
	procShellLoadImageW       = shellUser32.NewProc("LoadImageW")
	procShellMessageBoxW      = shellUser32.NewProc("MessageBoxW")
	procShellGetSysMetrics    = shellUser32.NewProc("GetSystemMetrics")
	procShellGetModuleHandle  = shellKernel.NewProc("GetModuleHandleW")
	procShellCoInitializeEx   = shellOle32.NewProc("CoInitializeEx")
	procShellCreateSolidBrush = shellGdi32.NewProc("CreateSolidBrush")
)

const (
	shellClassName = "YingShiMainWindow"

	wmThemeChanged = 0x031A
	wmSize         = 0x0005
	wmSetFocus     = 0x0007
	wmClose        = 0x0010
	wmDestroy      = 0x0002

	wsOverlappedWindow = 0x00CF0000
	wsCaption          = 0x00C00000
	wsThickFrame       = 0x00040000
	wsMinimizeBox      = 0x00020000
	wsMaximizeBox      = 0x00010000
	wsSysMenu          = 0x00080000

	gwlStyle            = ^uintptr(0xF) // -16
	swShow              = 5
	swpNoZOrder         = 0x0004
	swpFrameChanged     = 0x0020
	monitorDefaultNear  = 0x00000002
	coinitApartmentThrd = 0x2
	imageIcon           = 1
	lrLoadFromFile      = 0x00000010
	idiApplication      = 32512
)

type shellRect struct{ left, top, right, bottom int32 }

type shellPoint struct{ x, y int32 }

type shellMsg struct {
	hwnd     syscall.Handle
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       shellPoint
	lPrivate uint32
}

type shellWndClassEx struct {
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

type shellMonitorInfo struct {
	cbSize    uint32
	rcMonitor shellRect
	rcWork    shellRect
	dwFlags   uint32
}

var (
	shellMu          sync.Mutex
	fullscreenMu     sync.Mutex
	shellWindow      uintptr
	shellWebView     *edge.Chromium
	shellFullscreen  bool
	shellSavedStyle  uintptr
	shellSavedBounds shellRect
)

// Keep the native caption buttons, snap layouts and resize handles. Windows
// versions without per-window colors fall back to the dark-frame attribute.
func styleWindowFrame(hwnd uintptr) {
	if procDwmSetWindowAttribute.Find() != nil {
		return
	}
	const (
		darkMode       = 20
		legacyDarkMode = 19
		borderColor    = 34
		captionColor   = 35
		textColor      = 36
		noBorder       = 0xfffffffe // DWMWA_COLOR_NONE
	)
	set := func(attribute uintptr, value uint32) bool {
		hr, _, _ := procDwmSetWindowAttribute.Call(hwnd, attribute, uintptr(unsafe.Pointer(&value)), unsafe.Sizeof(value))
		return int32(hr) >= 0
	}
	if !set(darkMode, 1) {
		set(legacyDarkMode, 1)
	}
	set(borderColor, noBorder)
	set(captionColor, 0x00200e09) // COLORREF for the page background #090e20
	set(textColor, 0x00fff7f4)
}

// Run creates the application window, loads the page in an embedded WebView2
// and blocks until the window is closed.
func Run(address string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	setProcessDpiAwareness()
	_, _, _ = procShellCoInitializeEx.Call(0, coinitApartmentThrd)

	className, _ := syscall.UTF16PtrFromString(shellClassName)
	title, _ := syscall.UTF16PtrFromString("好看视频")
	cursor, _, _ := procShellLoadCursorW.Call(0, idiApplication)
	brush, _, _ := procShellCreateSolidBrush.Call(uintptr(0x00200e09)) // #090e20 in BGR
	var icon uintptr
	if iconPath, err := syscall.UTF16PtrFromString(filepath.Join(apppaths.ResourceRoot, "web", "assets", "app-icon.ico")); err == nil {
		if loaded, _, _ := procShellLoadImageW.Call(0, uintptr(unsafe.Pointer(iconPath)), imageIcon, 0, 0, lrLoadFromFile); loaded != 0 {
			icon = loaded
		}
	}
	hInstance, _, _ := procShellGetModuleHandle.Call(0)
	class := shellWndClassEx{
		lpfnWndProc:   shellWindowProc,
		hInstance:     syscall.Handle(hInstance),
		hIcon:         syscall.Handle(icon),
		hIconSm:       syscall.Handle(icon),
		hCursor:       syscall.Handle(cursor),
		hbrBackground: syscall.Handle(brush),
		lpszClassName: className,
	}
	class.cbSize = uint32(unsafe.Sizeof(class))
	if result, _, callErr := procShellRegisterClassExW.Call(uintptr(unsafe.Pointer(&class))); result == 0 {
		fmt.Fprintln(os.Stderr, "注册窗口类失败：", callErr)
		return
	}

	const width, height = 1280, 800
	screenWidth, _, _ := procShellGetSysMetrics.Call(0)
	screenHeight, _, _ := procShellGetSysMetrics.Call(1)
	x := (int(screenWidth) - width) / 2
	y := (int(screenHeight) - height) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	hwnd, _, callErr := procShellCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)),
		wsOverlappedWindow, uintptr(int32(x)), uintptr(int32(y)), width, height, 0, 0, hInstance, 0)
	if hwnd == 0 {
		fmt.Fprintln(os.Stderr, "创建应用窗口失败：", callErr)
		return
	}
	shellMu.Lock()
	shellWindow = hwnd
	shellMu.Unlock()
	styleWindowFrame(hwnd)
	procShellShowWindow.Call(hwnd, swShow)
	procShellUpdateWindow.Call(hwnd)

	webView := edge.NewChromium()
	webView.DataPath = filepath.Join(apppaths.DataRoot, "webview2")
	// Keep the player's expected behaviour: episodes may start without a click.
	browserArgs := []string{"--autoplay-policy=no-user-gesture-required"}
	if os.Getenv("YINGSHI_RENDER") == "software" {
		// Compatibility shortcut: D3D11 WARP rasterization when a GPU driver
		// renders the interface or video incorrectly.
		browserArgs = append(browserArgs, "--disable-gpu", "--use-angle=d3d11-warp")
	}
	if debugPort := os.Getenv("YINGSHI_DEBUG_PORT"); debugPort != "" {
		// Development aid: expose the page over the DevTools protocol so
		// performance can be measured on the real shell.
		browserArgs = append(browserArgs, "--remote-debugging-port="+debugPort)
	}
	webView.AdditionalBrowserArgs = browserArgs
	webView.SetErrorCallback(func(err error) {
		fmt.Fprintln(os.Stderr, "WebView2 错误：", err)
		notifyError("界面组件（WebView2）启动失败：\n" + err.Error())
	})
	if !webView.Embed(hwnd) {
		fmt.Fprintln(os.Stderr, "WebView2 初始化失败")
		return
	}
	// Keep the standard browser accelerators enabled so Ctrl+C, Ctrl+V,
	// Ctrl+X and Ctrl+A reach the focused HTML input controls.
	if settings, err := webView.GetSettings(); err == nil {
		_ = settings.PutAreBrowserAcceleratorKeysEnabled(true)
	}
	if webView.HasCapability(edge.BackgroundColor) {
		webView.SetBackgroundColour(0x09, 0x0e, 0x20, 0xff)
	}
	shellMu.Lock()
	shellWebView = webView
	shellMu.Unlock()
	webView.Resize()
	webView.Navigate(address)
	webView.Focus()

	var message shellMsg
	for {
		result, _, _ := procShellGetMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		if int32(result) <= 0 {
			break
		}
		procShellTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
		procShellDispatchMessageW.Call(uintptr(unsafe.Pointer(&message)))
	}
	closeWebView()
}

func shellHwnd() uintptr {
	shellMu.Lock()
	defer shellMu.Unlock()
	return shellWindow
}

func webViewValue() *edge.Chromium {
	shellMu.Lock()
	defer shellMu.Unlock()
	return shellWebView
}

// Quit closes the application window, which ends Run and the process.
func Quit() {
	if hwnd := shellHwnd(); hwnd != 0 {
		procShellPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
}

// Fullscreen switches the application window between fullscreen and its
// windowed geometry. It reports the effective state.
func Fullscreen(active bool) bool {
	hwnd := shellHwnd()
	if hwnd == 0 {
		return active
	}
	fullscreenMu.Lock()
	defer fullscreenMu.Unlock()
	shellMu.Lock()
	current := shellFullscreen
	shellMu.Unlock()
	if active == current {
		return current
	}
	if active {
		style, _, _ := procShellGetWindowLongPtr.Call(hwnd, gwlStyle)
		var bounds shellRect
		procShellGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&bounds)))
		shellMu.Lock()
		shellSavedStyle = style
		shellSavedBounds = bounds
		shellMu.Unlock()
		monitor, _, _ := procShellMonitorFromWin.Call(hwnd, monitorDefaultNear)
		info := shellMonitorInfo{cbSize: uint32(unsafe.Sizeof(shellMonitorInfo{}))}
		procShellGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info)))
		style &^= wsCaption | wsThickFrame | wsMinimizeBox | wsMaximizeBox | wsSysMenu
		procShellSetWindowLongPtr.Call(hwnd, gwlStyle, style)
		procShellSetWindowPos.Call(hwnd, 0,
			uintptr(info.rcMonitor.left), uintptr(info.rcMonitor.top),
			uintptr(info.rcMonitor.right-info.rcMonitor.left), uintptr(info.rcMonitor.bottom-info.rcMonitor.top),
			swpFrameChanged|swpNoZOrder)
	} else {
		shellMu.Lock()
		savedStyle := shellSavedStyle
		savedBounds := shellSavedBounds
		shellMu.Unlock()
		procShellSetWindowLongPtr.Call(hwnd, gwlStyle, savedStyle)
		procShellSetWindowPos.Call(hwnd, 0,
			uintptr(savedBounds.left), uintptr(savedBounds.top),
			uintptr(savedBounds.right-savedBounds.left), uintptr(savedBounds.bottom-savedBounds.top),
			swpFrameChanged|swpNoZOrder)
	}
	shellMu.Lock()
	shellFullscreen = active
	shellMu.Unlock()
	if webView := webViewValue(); webView != nil {
		_ = webView.NotifyParentWindowPositionChanged()
	}
	return active
}

var shellWindowProc = syscall.NewCallback(func(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case wmThemeChanged:
		styleWindowFrame(hwnd)
	case wmSize:
		if webView := webViewValue(); webView != nil {
			webView.Resize()
		}
		return 0
	case wmSetFocus:
		if webView := webViewValue(); webView != nil {
			webView.Focus()
		}
		return 0
	case wmClose:
		procShellDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procShellPostQuitMessage.Call(0)
		return 0
	}
	result, _, _ := procShellDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return result
})

func closeWebView() {
	shellMu.Lock()
	webView := shellWebView
	shellWebView = nil
	shellWindow = 0
	shellMu.Unlock()
	if webView != nil {
		webView.ShuttingDown()
	}
}

func notifyError(message string) {
	title, _ := syscall.UTF16PtrFromString("好看视频")
	text, _ := syscall.UTF16PtrFromString(message)
	procShellMessageBoxW.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x10)
}

// setProcessDpiAwareness makes the window per-monitor DPI aware so the
// WebView2 content and the embedded video surface share one coordinate space.
func setProcessDpiAwareness() {
	if proc := shellUser32.NewProc("SetProcessDpiAwarenessContext"); proc.Find() == nil {
		proc.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2
	}
}
