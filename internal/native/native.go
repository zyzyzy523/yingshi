// Package native is the in-process media engine bridge used by the desktop
// shell: the page drives a native player (libVLC) through HTTP, and state
// events flow back over server-sent events.
package native

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"
)

// Bounds is the video surface rectangle in CSS pixels. Seq orders updates so
// stale ones are never applied.
type Bounds struct {
	X, Y, Width, Height float64
	Visible, Contain    bool
	Ratio               float64
	Seq                 int
}

// CropGeometry asks VLC to crop the picture centrally to the visible area.
// An empty geometry restores VLC's original aspect ratio.
func (bounds Bounds) CropGeometry() string {
	w, h := math.Round(bounds.Width), math.Round(bounds.Height)
	if bounds.Contain || w < 1 || h < 1 {
		return ""
	}
	return fmt.Sprintf("%.0f:%.0f", w, h)
}

// State is the current playback snapshot. Flags: 1 error, 2 ended,
// 4 buffering.
type State struct {
	Position, Duration float64
	Paused             bool
	Width, Height      int
	BufferPercent      int
	Ended              bool
	Flags              int
}

// Player is implemented by each platform's embedded engine.
type Player interface {
	Available() bool
	Load(address string, start float64) error
	Stop() error
	Pause(paused bool) error
	Seek(position float64) error
	SetVolume(volume int) error
	SetRate(rate float64) error
	Bounds(bounds Bounds) error
	State() State
	Close()
}

// Hub fan-outs events to connected pages.
type Hub struct {
	mu          sync.Mutex
	subscribers map[chan []byte]struct{}
}

// NewHub creates an empty event hub.
func NewHub() *Hub { return &Hub{subscribers: map[chan []byte]struct{}{}} }

// Publish sends one JSON event to every subscriber without blocking.
func (hub *Hub) Publish(event map[string]any) {
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for channel := range hub.subscribers {
		select {
		case channel <- raw:
		default:
		}
	}
}

// Subscribe returns a channel and its cancel function.
func (hub *Hub) Subscribe() (<-chan []byte, func()) {
	channel := make(chan []byte, 64)
	hub.mu.Lock()
	hub.subscribers[channel] = struct{}{}
	hub.mu.Unlock()
	cancel := func() {
		hub.mu.Lock()
		if _, ok := hub.subscribers[channel]; ok {
			delete(hub.subscribers, channel)
			close(channel)
		}
		hub.mu.Unlock()
	}
	return channel, cancel
}

// Controller drives one platform player and publishes its state.
type Controller struct {
	player Player
	hub    *Hub

	mu      sync.Mutex
	session int
	active  bool
	stop    chan struct{}
	address string
}

// NewController wraps a platform player.
func NewController(player Player, hub *Hub) *Controller {
	return &Controller{player: player, hub: hub}
}

// Hub exposes the event stream for the SSE endpoint.
func (controller *Controller) Hub() *Hub { return controller.hub }

// Available reports whether the embedded engine exists.
func (controller *Controller) Available() bool {
	return controller != nil && controller.player != nil && controller.player.Available()
}

// Load starts playback for a page session.
func (controller *Controller) Load(address string, start float64, session int) error {
	if err := controller.player.Load(address, start); err != nil {
		controller.hub.Publish(map[string]any{"type": "error", "session": session, "message": err.Error()})
		return err
	}
	controller.mu.Lock()
	if controller.stop != nil {
		close(controller.stop)
	}
	stop := make(chan struct{})
	controller.stop = stop
	controller.session = session
	controller.active = true
	controller.address = address
	controller.mu.Unlock()
	go controller.poll(stop, session)
	return nil
}

func (controller *Controller) poll(stop <-chan struct{}, session int) {
	starting := true
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	ended := false
	retried := false
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		state := controller.player.State()
		if starting && (state.Width > 0 || state.Position > 0) {
			starting = false
			ticker.Reset(400 * time.Millisecond)
		}
		if state.Flags&1 != 0 {
			// Seeking or a buffer stall can make libVLC report an error even
			// though the stream is fine. Restart once at the last position
			// instead of tearing down the player (which left fullscreen).
			controller.mu.Lock()
			address := controller.address
			controller.mu.Unlock()
			if !retried && address != "" {
				retried = true
				controller.hub.Publish(map[string]any{
					"type": "state", "session": session, "paused": false, "buffering": true,
				})
				if err := controller.player.Load(address, state.Position); err == nil {
					continue
				}
			}
			controller.hub.Publish(map[string]any{"type": "error", "session": session, "message": "VLC 无法解码此视频，请切换线路。"})
			return
		}
		if state.Flags&2 != 0 && !ended {
			ended = true
			controller.hub.Publish(map[string]any{"type": "ended", "session": session})
		}
		controller.hub.Publish(map[string]any{
			"type": "state", "session": session,
			"position": state.Position, "duration": state.Duration,
			"paused": state.Paused, "seeking": false,
			"width": state.Width, "height": state.Height,
			"volume": 100, "speed": 1,
			"buffering":     state.Flags&4 != 0 || (state.Duration == 0 && !state.Paused),
			"bufferPercent": state.BufferPercent,
			"ended":         state.Ended || ended,
			"idle":          false, "audioOnly": false, "frameReady": true,
			"hardware": "auto", "engine": "libVLC",
		})
		if ended {
			return
		}
	}
}

// Stop ends playback.
func (controller *Controller) Stop() error {
	controller.mu.Lock()
	if controller.stop != nil {
		close(controller.stop)
		controller.stop = nil
	}
	controller.active = false
	controller.mu.Unlock()
	return controller.player.Stop()
}

// Control applies pause/seek/volume/speed actions.
func (controller *Controller) Control(action string, value any) error {
	switch action {
	case "pause":
		return controller.player.Pause(boolean(value, true))
	case "seek":
		return controller.player.Seek(number(value, 0))
	case "volume":
		return controller.player.SetVolume(int(number(value, 100)))
	case "speed":
		return controller.player.SetRate(number(value, 1))
	}
	return nil
}

// Bounds positions the video surface.
func (controller *Controller) Bounds(bounds Bounds) error {
	return controller.player.Bounds(bounds)
}

// Fullscreen acknowledges the page's fullscreen state.
func (controller *Controller) Fullscreen(active bool) (bool, error) {
	controller.hub.Publish(map[string]any{"type": "fullscreen", "fullscreen": active})
	return active, nil
}

func boolean(value any, fallback bool) bool {
	if typed, ok := value.(bool); ok {
		return typed
	}
	return fallback
}

func number(value any, fallback float64) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		parsed, err := typed.Float64()
		if err == nil {
			return parsed
		}
	}
	return fallback
}
