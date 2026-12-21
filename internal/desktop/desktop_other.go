//go:build !darwin && !windows

package desktop

import (
	"os/exec"
	"runtime"
)

// Run opens the address in the system browser. On Windows this uses the
// default URL handler, so no Electron or bundled browser runtime is needed.
func Run(address string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
	case "linux":
		command = exec.Command("xdg-open", address)
	default:
		command = exec.Command("open", address)
	}
	_ = command.Start()
}

// Quit is a no-op outside the native macOS window.
func Quit() {}

func PickVideo(string) (string, error) { return "", exec.ErrNotFound }
