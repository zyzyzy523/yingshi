//go:build windows

package desktop

import (
	"syscall"
	"time"
	"unsafe"
)

// The floating host and its child are owned exclusively by the video thread.
// Keeping the host unowned lets it stay visible when the main window minimizes.
var (
	pipHost         uintptr
	pipAttached     bool
	pipProc         = syscall.NewCallback(pipWindowProc)
	setVideoParent  = videoUser32.NewProc("SetParent")
	videoIsIconic   = videoUser32.NewProc("IsIconic")
	videoForeground = videoUser32.NewProc("SetForegroundWindow")
)

const wmVideoLayout = 0x8000 + 17 // WM_APP

func createPiPHost(parent uintptr) uintptr {
	instance, _, _ := procVGetModuleHandleW.Call(0)
	name, _ := syscall.UTF16PtrFromString("YingShiFloatingVideo")
	title, _ := syscall.UTF16PtrFromString("画中画 · 单击播放或暂停")
	cursor, _, _ := procVLoadCursorW.Call(0, 32512)
	brush, _, _ := procShellCreateSolidBrush.Call(0)
	class := videoWndClassEx{
		lpfnWndProc: pipProc, hInstance: syscall.Handle(instance),
		lpszClassName: name, hCursor: syscall.Handle(cursor), hbrBackground: syscall.Handle(brush),
	}
	class.cbSize = uint32(unsafe.Sizeof(class))
	procVRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
	monitor, _, _ := procShellMonitorFromWin.Call(parent, monitorDefaultNear)
	info := shellMonitorInfo{cbSize: uint32(unsafe.Sizeof(shellMonitorInfo{}))}
	procShellGetMonitorInfoW.Call(monitor, uintptr(unsafe.Pointer(&info)))
	work := info.rcWork
	w := min(640, max(320, (work.right-work.left)/3))
	h := w*9/16 + pipScale(parent, 68)
	const topmostTool = 0x00000008 | 0x00000080 // WS_EX_TOPMOST | WS_EX_TOOLWINDOW
	hwnd, _, _ := procVCreateWindowExW.Call(topmostTool, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(title)),
		wsCaption|wsSysMenu|wsThickFrame|0x02000000, uintptr(work.right-w-20), uintptr(work.bottom-h-20),
		uintptr(w), uintptr(h), 0, 0, instance, 0)
	if hwnd != 0 {
		styleWindowFrame(hwnd)
	}
	return hwnd
}

func fitPiPChild(child uintptr) {
	rect := pipBarRect(pipHost)
	procVMoveWindow.Call(child, 0, 0, uintptr(rect.right), uintptr(rect.top), 1)
	invalidatePiPBar()
}

func returnFromPiP() {
	embedded.mu.Lock()
	parent, notify, session := embedded.parent, embedded.pipExit, embedded.bounds.Session
	embedded.mu.Unlock()
	if iconic, _, _ := videoIsIconic.Call(parent); iconic != 0 {
		procVShowWindow.Call(parent, 9) // SW_RESTORE
	}
	videoForeground.Call(parent)
	if notify != nil {
		notify(session)
	}
}

func pipWindowProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case 0x000f: // WM_PAINT
		paintPiPBar(hwnd)
		return 0
	case 0x0201, 0x0200, 0x0202: // WM_LBUTTONDOWN, WM_MOUSEMOVE, WM_LBUTTONUP
		pipPointer(hwnd, message, lParam)
		return 0
	case 0x0215: // WM_CAPTURECHANGED
		if pipDragging {
			pipDragging = false
			pipPendingUntil = time.Time{}
			updatePiPClock()
		}
		return 0
	case wmClose:
		returnFromPiP()
		return 0
	case wmSize:
		if pipAttached {
			embedded.mu.Lock()
			child := embedded.hwnd
			embedded.mu.Unlock()
			fitPiPChild(child)
		}
		return 0
	case wmThemeChanged:
		styleWindowFrame(hwnd)
	}
	result, _, _ := procVDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return result
}

func setVideoPiP(child uintptr, active bool) {
	if active == pipAttached {
		return
	}
	embedded.mu.Lock()
	parent := embedded.parent
	embedded.mu.Unlock()
	if active {
		if pipHost == 0 {
			pipHost = createPiPHost(parent)
		}
		if pipHost == 0 {
			returnFromPiP()
			return
		}
		parent = pipHost
	}
	// Both parents are real HWNDs. A successful SetParent returns the old one.
	if old, _, _ := setVideoParent.Call(child, parent); old == 0 {
		if active {
			returnFromPiP()
		}
		return
	}
	pipAttached = active
	if active {
		fitPiPChild(child)
		procVShowWindow.Call(pipHost, 4) // SW_SHOWNOACTIVATE
	} else {
		resetPiPClock(-1)
		procVShowWindow.Call(pipHost, swHideVideo)
	}
}
