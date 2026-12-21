//go:build windows

package desktop

import (
	"os"
	"path/filepath"
	"syscall"
)

var (
	kernel32        = syscall.NewLazyDLL("kernel32.dll")
	procFreeConsole = kernel32.NewProc("FreeConsole")
)

// DetachConsole removes the console window when the GUI app was started from
// a console or built without the windowsgui subsystem.
func DetachConsole() {
	_, _, _ = procFreeConsole.Call()
}

// RedirectLogs keeps diagnostics in a file instead of a console window.
func RedirectLogs(directory string) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return
	}
	file, err := os.OpenFile(filepath.Join(directory, "yingshi.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	os.Stdout = file
	os.Stderr = file
}
