//go:build !windows

package desktop

// Fullscreen is a no-op outside the Windows shell; the page layout alone
// handles the fullscreen presentation there.
func Fullscreen(active bool) bool { return active }
