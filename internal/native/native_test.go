package native

import (
	"slices"
	"testing"
)

func TestCropGeometry(t *testing.T) {
	for _, tc := range []struct {
		bounds Bounds
		want   string
	}{
		{Bounds{Width: 1280, Height: 720}, "1280:720"},
		{Bounds{Width: 800.5, Height: 599.9, Ratio: 2}, "801:600"},
		{Bounds{Width: 900, Height: 390, Contain: true}, ""},
		{Bounds{Width: 1280, Height: 720, PiP: true}, ""},
		{Bounds{}, ""},
	} {
		if got := tc.bounds.CropGeometry(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

type floatingSurface struct {
	Player
	updates []Bounds
	pauses  []bool
}

func (s *floatingSurface) Bounds(b Bounds) error {
	s.updates = append(s.updates, b)
	return nil
}
func (s *floatingSurface) Pause(pause bool) error {
	s.pauses = append(s.pauses, pause)
	return nil
}

func TestPiPRespectsPauseAndSession(t *testing.T) {
	surface := &floatingSurface{}
	controller := NewController(surface, NewHub())
	controller.session, controller.active = 7, true
	for i, b := range []Bounds{
		{Session: 7, Visible: false},
		{Session: 7, Visible: true, PiP: true},
		{Session: 7, Visible: true, PiP: true, Loading: true},
		{Session: 7, Visible: true, PiP: true},
	} {
		b.Seq = i + 1
		if err := controller.Bounds(b); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			controller.Control("pause", true, 7, 0)
		}
	}
	if len(surface.pauses) != 3 || !surface.pauses[0] || surface.pauses[1] || !surface.pauses[2] {
		t.Fatalf("expected hold, resume, hold and no resume over user pause, got %v", surface.pauses)
	}
	controller.Bounds(Bounds{Visible: true, PiP: true, Session: 6, Seq: 5})
	controller.active = false
	controller.Bounds(Bounds{Visible: true, PiP: true, Session: 7, Seq: 6})
	if len(surface.updates) != 4 {
		t.Fatal("a stopped or stale session reopened PiP")
	}
}

type pipTestSurface struct {
	floatingSurface
	seek         func(int, float64)
	updatesClock [][3]float64
}

func (s *pipTestSurface) SetPiPSeek(seek func(int, float64)) { s.seek = seek }
func (s *pipTestSurface) SetPiPProgress(session int, position, duration float64) {
	s.updatesClock = append(s.updatesClock, [3]float64{float64(session), position, duration})
}

func TestPiPProgress(t *testing.T) {
	s := &pipTestSurface{}
	c := NewController(s, NewHub())
	c.session, c.active = 7, true
	events, cancel := c.Hub().Subscribe()
	defer cancel()
	s.seek(7, 15.5)
	select {
	case raw := <-events:
		if string(raw) != `{"position":15.5,"session":7,"type":"pipseek"}` {
			t.Fatalf("unexpected PiP event %s", raw)
		}
	default:
		t.Fatal("missing PiP seek event")
	}
	for _, b := range []Bounds{{Visible: true, Session: 7}, {PiP: true, Session: 7}, {Visible: true, PiP: true, Session: 8}} {
		c.bounds = b
		c.updatePiPProgressLocked(State{Position: 12, Duration: 60})
	}
	c.bounds = Bounds{Visible: true, PiP: true, Session: 7}
	for _, state := range []State{{Position: 12, Duration: 60}, {Position: -1, Duration: -1}, {Position: 15, Duration: 0}, {Position: 65, Duration: 60}, {Flags: 2, Duration: 60}} {
		c.updatePiPProgressLocked(state)
	}
	want := [][3]float64{{7, 12, 60}, {7, 0, 0}, {7, 15, 0}, {7, 60, 60}, {7, 60, 60}}
	if !slices.Equal(s.updatesClock, want) {
		t.Fatalf("PiP progress = %v, want %v", s.updatesClock, want)
	}
}
