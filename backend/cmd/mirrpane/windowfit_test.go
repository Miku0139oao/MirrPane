package main

import "testing"

func TestEffectiveLandscape(t *testing.T) {
	cases := []struct {
		w, h, turns int
		want        bool
	}{
		{2560, 1440, 0, true},
		{1178, 2556, 0, false},
		{2560, 1440, 1, false},
		{1178, 2556, 1, true},
		{2560, 1440, 2, true},
		{1178, 2556, 3, true},
		{1000, 1000, 0, true},
		{1000, 1000, 1, false},
		{0, 100, 0, false},
	}
	for _, c := range cases {
		if got := effectiveLandscape(c.w, c.h, c.turns); got != c.want {
			t.Errorf("effectiveLandscape(%d, %d, %d) = %v, want %v", c.w, c.h, c.turns, got, c.want)
		}
	}
}

func TestOrientationTrackerReportsFlipsOnly(t *testing.T) {
	var tr orientationTracker
	if tr.update(true) {
		t.Fatal("the first picture must not count as a flip")
	}
	if tr.update(true) {
		t.Fatal("the same orientation must not count as a flip")
	}
	if !tr.update(false) {
		t.Fatal("portrait after landscape must count as a flip")
	}
	if tr.update(false) {
		t.Fatal("staying portrait must not count as a flip")
	}
	if !tr.update(true) {
		t.Fatal("landscape after portrait must count as a flip")
	}
}

func TestRotatedContentSize(t *testing.T) {
	cases := []struct {
		w, h, maxW, maxH int
		wantW, wantH     int
	}{
		// Swaps width and height when the result fits.
		{1000, 560, 1872, 1032, 560, 1000},
		// Shrinks proportionally to fit the work area, keeping the aspect:
		// 1280×800 swaps to 800×1280, which is too tall for an 800-high
		// work area, so it scales by 0.625 to 500×800.
		{1280, 800, 1872, 800, 500, 800},
		// 800×1280 swaps to 1280×800, which already fits.
		{800, 1280, 1872, 800, 1280, 800},
		// No bounds: plain swap.
		{640, 360, 0, 0, 360, 640},
		// Degenerate sizes pass through.
		{0, 500, 1000, 1000, 0, 500},
	}
	for _, c := range cases {
		gw, gh := rotatedContentSize(c.w, c.h, c.maxW, c.maxH)
		if gw != c.wantW || gh != c.wantH {
			t.Errorf("rotatedContentSize(%d, %d, %d, %d) = %d×%d, want %d×%d",
				c.w, c.h, c.maxW, c.maxH, gw, gh, c.wantW, c.wantH)
		}
		if c.maxW > 0 && c.maxH > 0 && (gw > c.maxW || gh > c.maxH) {
			t.Errorf("rotatedContentSize(%d, %d, %d, %d) = %d×%d exceeds the bounds",
				c.w, c.h, c.maxW, c.maxH, gw, gh)
		}
	}
}

// Without a window (headless tests, demo runs before the window exists) the
// orientation note must not panic or mark anything.
func TestNotePictureOrientationWithoutWindow(t *testing.T) {
	a := &mirrpaneApp{}
	a.notePictureOrientation(2560, 1440)
	a.notePictureOrientation(1178, 2556)
	a.notePictureOrientation(0, 0)
	if !a.orient.known || a.orient.landscape {
		t.Fatalf("tracker = %+v, want known portrait", a.orient)
	}
}
