package native

import "testing"

func TestCropGeometry(t *testing.T) {
	for _, tc := range []struct {
		bounds Bounds
		want   string
	}{
		{Bounds{Width: 1280, Height: 720}, "1280:720"},
		{Bounds{Width: 800.5, Height: 599.9, Ratio: 2}, "801:600"},
		{Bounds{Width: 900, Height: 390, Contain: true}, ""},
		{Bounds{}, ""},
	} {
		if got := tc.bounds.CropGeometry(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
