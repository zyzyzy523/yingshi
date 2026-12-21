//go:build !darwin && !windows

package desktop

import "yingshi/internal/native"

// NativePlayer is unavailable outside macOS; Windows keeps the in-process
// libVLC window hand-off.
func NativePlayer() native.Player { return nil }
