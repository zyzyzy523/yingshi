// Package native is the in-process media engine bridge used by the desktop
// shell: the page drives a native player (libVLC) through HTTP, and state
// events flow back over server-sent events.
package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// Bounds is the video surface rectangle in CSS pixels. Seq orders updates so
// stale ones are never applied.
type Bounds struct {
	X, Y, Width, Height       float64
	Visible, Contain, Loading bool
	PiP                       bool
	Session                   int
	Ratio                     float64
	Seq                       int
}

// CropGeometry asks VLC to crop the picture centrally to the visible area.
// An empty geometry restores VLC's original aspect ratio.
func (bounds Bounds) CropGeometry() string {
	w, h := math.Round(bounds.Width), math.Round(bounds.Height)
	if bounds.PiP || bounds.Contain || w < 1 || h < 1 {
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
	DisplayedFrames    int
	Ended              bool
	Flags              int
}

type AudioTrack struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type AudioState struct {
	Tracks  []AudioTrack `json:"tracks"`
	Track   int          `json:"track"`
	Channel int          `json:"channel"`
}

// MediaOptions scales the network clock (ms), progressive read-ahead (KiB)
// and the separate adaptive HLS/DASH buffer (ms) from their 1x defaults.
func MediaOptions(multiplier int) [3]string {
	multiplier = min(5, max(1, multiplier))
	return [3]string{
		fmt.Sprintf(":network-caching=%d", 600*multiplier),
		fmt.Sprintf(":prefetch-buffer-size=%d", 16384*multiplier),
		fmt.Sprintf(":adaptive-maxbuffer=%d", 30000*multiplier),
	}
}

// Player is implemented by each platform's embedded engine.
type Player interface {
	Available() bool
	Load(address string, start float64, multiplier int) error
	Audio(action string, value int) (AudioState, error)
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

	mu            sync.Mutex
	session       int
	active        bool
	stop          chan struct{}
	seekRequested chan struct{}
	bounds        Bounds
	held          bool
	userPaused    bool
	frameWatch    *seekWatch
	seekSeq       int
}

// NewController wraps a platform player.
func NewController(player Player, hub *Hub) *Controller {
	controller := &Controller{player: player, hub: hub}
	// Windows receives clicks directly on the native video child window.
	// Route them through the same pause intent as the web controls.
	if surface, ok := player.(interface{ SetPauseToggle(func()) }); ok {
		surface.SetPauseToggle(func() {
			controller.mu.Lock()
			defer controller.mu.Unlock()
			if controller.active {
				controller.pauseLocked(!controller.userPaused)
			}
		})
	}
	if surface, ok := player.(interface{ SetPiPExit(func(int)) }); ok {
		surface.SetPiPExit(func(session int) {
			hub.Publish(map[string]any{"type": "leavepip", "session": session})
		})
	}
	if surface, ok := player.(interface{ SetPiPSeek(func(int, float64)) }); ok {
		surface.SetPiPSeek(func(session int, position float64) {
			hub.Publish(map[string]any{"type": "pipseek", "session": session, "position": position})
		})
	}
	return controller
}

// Hub exposes the event stream for the SSE endpoint.
func (controller *Controller) Hub() *Hub { return controller.hub }

// Available reports whether the embedded engine exists.
func (controller *Controller) Available() bool {
	return controller != nil && controller.player != nil && controller.player.Available()
}

// Load starts playback for a page session.
func (controller *Controller) Load(address string, start float64, session, multiplier int) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if err := controller.player.Load(address, start, multiplier); err != nil {
		controller.hub.Publish(map[string]any{"type": "error", "session": session, "message": err.Error()})
		return err
	}
	if controller.stop != nil {
		close(controller.stop)
	}
	stop := make(chan struct{})
	controller.stop = stop
	controller.seekRequested = make(chan struct{}, 1)
	controller.session = session
	controller.active = true
	controller.held, controller.userPaused = false, false
	controller.frameWatch = nil
	controller.seekSeq = 0
	if controller.bounds.Session == session && controller.bounds.Seq > 0 && (!controller.bounds.Visible || controller.bounds.Loading) {
		controller.holdLocked(true)
	}
	go controller.poll(stop, controller.seekRequested, session, address, multiplier)
	return nil
}

func (controller *Controller) poll(stop, seekRequested <-chan struct{}, session int, address string, multiplier int) {
	starting := true
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	ended := false
	retried := false
	var fastUntil time.Time
	for {
		select {
		case <-stop:
			return
		case <-seekRequested:
			// Poll briefly at startup cadence so a cached seek can finish
			// before the page shows its loading indicator.
			fastUntil = time.Now().Add(1500 * time.Millisecond)
			ticker.Reset(80 * time.Millisecond)
			continue
		case <-ticker.C:
		}
		controller.mu.Lock()
		if controller.stop != stop {
			controller.mu.Unlock()
			return
		}
		state := controller.player.State()
		if controller.held {
			// VLC can ignore a pause issued before the first frame or
			// while replacing a stream. Reapply once it starts running.
			if !state.Paused {
				controller.player.Pause(true)
			}
			// The decoder is paused while the surface is obscured. Keep
			// the controls tied to the user's requested play/pause state.
			state.Paused = controller.userPaused
		}
		controller.updatePiPProgressLocked(state)
		failed := controller.observeSeekLocked(state)
		seq, held := controller.seekSeq, controller.held
		controller.mu.Unlock()
		if failed {
			controller.hub.Publish(map[string]any{"type": "error", "session": session, "seekSeq": seq, "message": "跳转后没有收到新画面，已暂停播放。"})
			continue
		}
		if starting && (state.Width > 0 || state.Position > 0) {
			starting = false
			if fastUntil.IsZero() {
				ticker.Reset(400 * time.Millisecond)
			}
		}
		if !fastUntil.IsZero() && time.Now().After(fastUntil) {
			fastUntil = time.Time{}
			if !starting {
				ticker.Reset(400 * time.Millisecond)
			}
		}
		if state.Flags&1 != 0 {
			// Seeking or a buffer stall can make libVLC report an error even
			// though the stream is fine. Restart once at the last position
			// instead of tearing down the player (which left fullscreen).
			if !retried && address != "" {
				retried = true
				controller.hub.Publish(map[string]any{
					"type": "state", "session": session, "paused": false, "buffering": true,
				})
				controller.mu.Lock()
				if controller.stop != stop {
					controller.mu.Unlock()
					return
				}
				err := controller.player.Load(address, state.Position, multiplier)
				controller.frameWatch = nil
				if err == nil && (controller.held || controller.userPaused) {
					controller.player.Pause(true)
				}
				controller.mu.Unlock()
				if err == nil {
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
			"paused": state.Paused, "seeking": false, "seekSeq": seq,
			"width": state.Width, "height": state.Height,
			"volume": 100, "speed": 1,
			"buffering":     state.Flags&4 != 0 || (starting && state.Duration == 0 && !state.Paused),
			"bufferPercent": state.BufferPercent, "displayedFrames": state.DisplayedFrames, "held": held,
			"ended": state.Ended || ended,
			"idle":  false, "audioOnly": false, "frameReady": state.Width > 0 && state.Flags&4 == 0,
			"hardware": "auto", "engine": "libVLC",
		})
		if ended {
			return
		}
	}
}

// Reuse the playback clock. Platform implementations enqueue UI updates
// without waiting for the window thread or calling back into the controller.
func (controller *Controller) updatePiPProgressLocked(state State) {
	b := controller.bounds
	if !b.Visible || !b.PiP || b.Session != controller.session {
		return
	}
	if surface, ok := controller.player.(interface{ SetPiPProgress(int, float64, float64) }); ok {
		position, duration := state.Position, state.Duration
		if !(duration > 0) || math.IsInf(duration, 0) {
			duration = 0
		}
		if !(position >= 0) || math.IsInf(position, 0) {
			position = 0
		}
		if duration > 0 && (position > duration || state.Flags&2 != 0) {
			position = duration
		}
		surface.SetPiPProgress(b.Session, position, duration)
	}
}

// Stop ends playback.
func (controller *Controller) Stop() error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.stop != nil {
		close(controller.stop)
		controller.stop = nil
	}
	controller.active = false
	controller.held = false
	controller.frameWatch = nil
	return controller.player.Stop()
}

// Audio reads or changes only the player that opened the settings dialog.
func (controller *Controller) Audio(session int, action string, value int) (AudioState, error) {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if !controller.active || controller.session != session {
		return AudioState{}, errors.New("播放已切换，请重新打开播放设置")
	}
	switch action {
	case "get":
	case "track":
		if value < 0 || value > math.MaxInt32 {
			return AudioState{}, errors.New("无效的音轨")
		}
	case "channel":
		// libVLC 3 stereo, left only, right only.
		if value != 1 && value != 3 && value != 4 {
			return AudioState{}, errors.New("无效的声道")
		}
	default:
		return AudioState{}, errors.New("未知的音频操作")
	}
	return controller.player.Audio(action, value)
}

func (controller *Controller) pauseLocked(paused bool) error {
	controller.userPaused = paused
	if controller.held {
		return nil
	}
	return controller.player.Pause(paused)
}

// Control applies pause/seek/volume/speed actions.
func (controller *Controller) Control(action string, value any, session, seq int) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if !controller.active || (session != 0 && session != controller.session) {
		return nil
	}
	switch action {
	case "pause":
		return controller.pauseLocked(boolean(value, true))
	case "seek":
		if seq > 0 && seq <= controller.seekSeq {
			return nil
		}
		controller.seekSeq = seq
		target := number(value, 0)
		err := controller.player.Seek(target)
		if err == nil {
			controller.frameWatch = &seekWatch{target: target, frames: -1}
			select {
			case controller.seekRequested <- struct{}{}:
			default:
			}
		}
		return err
	case "volume":
		return controller.player.SetVolume(int(number(value, 100)))
	case "speed":
		return controller.player.SetRate(number(value, 1))
	}
	return nil
}

// Pause before concealing the surface and reveal it before resuming. A
// deliberate pause while loading takes precedence over the automatic resume.
func (controller *Controller) holdLocked(hold bool) {
	if hold == controller.held {
		return
	}
	controller.held = hold
	if !controller.userPaused {
		controller.player.Pause(hold)
	}
}

func (controller *Controller) Bounds(bounds Bounds) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if bounds.Seq > 0 && bounds.Seq < controller.bounds.Seq {
		return nil
	}
	// A delayed layout update must never reopen a detached window after stop.
	if bounds.PiP && (bounds.Session < controller.session || (!controller.active && bounds.Session == controller.session)) {
		return nil
	}
	controller.bounds = bounds
	current := controller.active && controller.session == bounds.Session
	hold := !bounds.Visible || bounds.Loading
	if current && hold {
		controller.holdLocked(true)
	}
	if err := controller.player.Bounds(bounds); err != nil {
		return err
	}
	if current && !hold {
		controller.holdLocked(false)
	}
	return nil
}

// VLC can report a valid size and a running audio clock long after its video
// decoder stalls. Watch actual displayed frames, allowing for VLC's coarse
// stats interval. Retry once at the requested position, then let the page
// choose its normal alternate decoder instead of playing audio indefinitely.
type seekWatch struct {
	target  float64
	frames  int
	since   time.Time
	retried bool
}

func (controller *Controller) observeSeekLocked(state State) bool {
	w := controller.frameWatch
	if w == nil {
		return false
	}
	if state.Flags&3 != 0 || state.DisplayedFrames < 0 {
		controller.frameWatch = nil
		return false
	}
	if controller.held || state.Paused || state.Flags&4 != 0 || (state.Width == 0 && state.DisplayedFrames == 0) {
		w.since = time.Time{}
		return false
	}
	if w.since.IsZero() {
		w.frames = state.DisplayedFrames
		w.since = time.Now()
		return false
	}
	if state.DisplayedFrames > w.frames && state.Width > 0 {
		controller.frameWatch = nil
		return false
	}
	if time.Since(w.since) < 3*time.Second || math.Abs(state.Position-w.target) < 0.5 {
		return false
	}
	if !w.retried {
		w.retried = true
		w.since = time.Time{}
		controller.player.Seek(w.target)
		return false
	}
	controller.frameWatch = nil
	controller.userPaused = true
	controller.player.Pause(true)
	return true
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
