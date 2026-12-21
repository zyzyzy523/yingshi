// Package player selects the platform native playback engine.
package player

// Playback opens a media address in the platform native player.
type Playback interface {
	Play(address, title string) error
}
