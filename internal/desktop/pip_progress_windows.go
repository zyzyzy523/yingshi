//go:build windows

package desktop

import (
	"fmt"
	"math"
	"syscall"
	"time"
	"unsafe"
)

const wmPiPProgress = 0x8000 + 18 // WM_APP

type pipClock struct {
	session            int
	position, duration float64
}

// Only the video thread changes the displayed value and drag state. The
// controller posts snapshots to the video child, which outlives the host.
var (
	pipDisplay      pipClock
	pipDragging     bool
	pipPendingUntil time.Time
	pipGetDPI       = videoUser32.NewProc("GetDpiForWindow")
	pipBeginPaint   = videoUser32.NewProc("BeginPaint")
	pipEndPaint     = videoUser32.NewProc("EndPaint")
	pipInvalidate   = videoUser32.NewProc("InvalidateRect")
	pipDrawText     = videoUser32.NewProc("DrawTextW")
	pipFillRect     = videoUser32.NewProc("FillRect")
	pipCapture      = videoUser32.NewProc("SetCapture")
	pipRelease      = videoUser32.NewProc("ReleaseCapture")
	pipStockObject  = shellGdi32.NewProc("GetStockObject")
	pipBrushColor   = shellGdi32.NewProc("SetDCBrushColor")
	pipTextColor    = shellGdi32.NewProc("SetTextColor")
	pipTextMode     = shellGdi32.NewProc("SetBkMode")
	pipSelect       = shellGdi32.NewProc("SelectObject")
	pipEllipse      = shellGdi32.NewProc("Ellipse")
	pipCreateFont   = shellGdi32.NewProc("CreateFontW")
	pipDelete       = shellGdi32.NewProc("DeleteObject")
)

func (windowsPlayer) SetPiPSeek(seek func(int, float64)) {
	embedded.mu.Lock()
	embedded.pipSeek = seek
	embedded.mu.Unlock()
}

func (windowsPlayer) SetPiPProgress(session int, position, duration float64) {
	embedded.mu.Lock()
	embedded.progress = pipClock{session, position, duration}
	child := embedded.hwnd
	embedded.mu.Unlock()
	if child != 0 {
		procShellPostMessageW.Call(child, wmPiPProgress, 0, 0)
	}
}

func updatePiPClock() {
	if !pipAttached || pipDragging {
		return
	}
	embedded.mu.Lock()
	clock, bounds := embedded.progress, embedded.bounds
	embedded.mu.Unlock()
	if !bounds.PiP || clock.session != bounds.Session || clock.session != pipDisplay.session {
		return
	}
	if time.Now().Before(pipPendingUntil) && math.Abs(clock.position-pipDisplay.position) > .5 {
		return
	}
	pipPendingUntil = time.Time{}
	if pipDisplay != clock {
		pipDisplay = clock
		invalidatePiPBar()
	}
}

func resetPiPClock(session int) {
	if pipDragging {
		pipDragging = false
		pipRelease.Call()
	}
	pipPendingUntil = time.Time{}
	pipDisplay = pipClock{session: session}
	invalidatePiPBar()
}

func pipScale(hwnd uintptr, pixels int32) int32 {
	if pipGetDPI.Find() == nil {
		if dpi, _, _ := pipGetDPI.Call(hwnd); dpi != 0 {
			return (pixels*int32(dpi) + 48) / 96
		}
	}
	return pixels
}

func pipBarRect(hwnd uintptr) shellRect {
	var r shellRect
	procShellGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	r.top = max(0, r.bottom-pipScale(hwnd, 36))
	return r
}

func invalidatePiPBar() {
	r := pipBarRect(pipHost)
	pipInvalidate.Call(pipHost, uintptr(unsafe.Pointer(&r)), 0)
}

// Omit the labels if a narrow window would leave too little room to seek.
func pipTrack(hwnd uintptr, r shellRect) (int32, int32, bool) {
	labels := r.right >= pipScale(hwnd, 224)
	margin := pipScale(hwnd, 64)
	if !labels {
		margin = pipScale(hwnd, 10)
	}
	return margin, r.right - margin, labels
}

func pipPointer(hwnd uintptr, message uint32, lParam uintptr) {
	if !pipAttached || pipDisplay.duration <= 0 {
		return
	}
	r := pipBarRect(hwnd)
	left, right, _ := pipTrack(hwnd, r)
	x, y := int32(int16(lParam)), int32(int16(lParam>>16))
	if message == 0x0201 && y >= r.top && x >= left-6 && x <= right+6 && right > left {
		pipCapture.Call(hwnd)
		pipDragging = true
	}
	if !pipDragging {
		return
	}
	if right > left {
		pipDisplay.position = pipDisplay.duration * float64(min(right, max(left, x))-left) / float64(right-left)
		invalidatePiPBar()
	}
	if message == 0x0202 {
		pipDragging = false
		pipRelease.Call()
		pipPendingUntil = time.Now().Add(1500 * time.Millisecond)
		embedded.mu.Lock()
		seek := embedded.pipSeek
		embedded.mu.Unlock()
		if seek != nil {
			seek(pipDisplay.session, pipDisplay.position)
		}
	}
}

func pipTime(seconds float64) string {
	n := int(seconds)
	if n >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", n/3600, n/60%60, n%60)
	}
	return fmt.Sprintf("%d:%02d", n/60, n%60)
}

func paintPiPBar(hwnd uintptr) {
	var paint struct {
		dc                 uintptr
		erase              int32
		rect               shellRect
		restore, incUpdate int32
		reserved           [32]byte
	}
	dc, _, _ := pipBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&paint)))
	defer pipEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&paint)))
	r := pipBarRect(hwnd)
	left, right, labels := pipTrack(hwnd, r)
	brush, _, _ := pipStockObject.Call(18) // DC_BRUSH
	fill := func(rect shellRect, color uintptr) {
		pipBrushColor.Call(dc, color)
		pipFillRect.Call(dc, uintptr(unsafe.Pointer(&rect)), brush)
	}
	fill(r, 0x28130b)
	if right <= left {
		return
	}
	center, half := (r.top+r.bottom)/2, pipScale(hwnd, 2)
	fill(shellRect{left, center - half, right, center + half}, 0x5b4939)
	if pipDisplay.duration > 0 {
		x := left + int32(float64(right-left)*pipDisplay.position/pipDisplay.duration)
		fill(shellRect{left, center - half, x, center + half}, 0xd6ef63)
		radius := pipScale(hwnd, 5)
		pen, _, _ := pipStockObject.Call(8) // NULL_PEN
		pipSelect.Call(dc, pen)
		pipSelect.Call(dc, brush)
		pipEllipse.Call(dc, uintptr(x-radius), uintptr(center-radius), uintptr(x+radius), uintptr(center+radius))
	}
	if labels {
		face, _ := syscall.UTF16PtrFromString("Segoe UI")
		font, _, _ := pipCreateFont.Call(uintptr(-pipScale(hwnd, 12)), 0, 0, 0, 500, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(face)))
		old, _, _ := pipSelect.Call(dc, font)
		pipTextMode.Call(dc, 1) // TRANSPARENT
		pipTextColor.Call(dc, 0xf5ede8)
		label := func(rect shellRect, text string) {
			value, _ := syscall.UTF16PtrFromString(text)
			pipDrawText.Call(dc, uintptr(unsafe.Pointer(value)), ^uintptr(0), uintptr(unsafe.Pointer(&rect)), 0x25) // centered, single line
		}
		total := "--:--"
		if pipDisplay.duration > 0 {
			total = pipTime(pipDisplay.duration)
		}
		label(shellRect{0, r.top, left, r.bottom}, pipTime(pipDisplay.position))
		label(shellRect{right, r.top, r.right, r.bottom}, total)
		pipSelect.Call(dc, old)
		pipDelete.Call(font)
	}
}
