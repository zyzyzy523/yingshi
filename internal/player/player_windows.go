//go:build windows

package player

// New returns no separate VLC launcher: Windows uses the embedded player in
// the desktop package.
func New() Playback { return nil }

// Available reports that no external VLC program is used.
func Available() bool { return false }
