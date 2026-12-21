//go:build !windows

package player

// New is unavailable on this platform.
func New() Playback { return nil }

// Available is always false on this platform.
func Available() bool { return false }
