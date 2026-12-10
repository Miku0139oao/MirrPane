package main

import (
	"time"

	"github.com/egoist/mygo/ui"
)

// Motion values shared by every control, from the mygo-master playbook:
// presses are short and small, hover fades are shorter still. Nothing runs
// past 240ms and nothing runs at rest, so idle screens keep asking for no
// frames.
var (
	pressMotion  = ui.Animation{Duration: 100 * time.Millisecond}
	fadeMotion   = ui.Animation{Duration: 120 * time.Millisecond}
	quickMotion  = ui.Animation{Duration: 150 * time.Millisecond}
	switchMotion = ui.Animation{Duration: 140 * time.Millisecond}
)

// progress eases a 0..1 scalar toward on with motion: the hover fade that
// survives a pointer that keeps moving, since only the target changes.
func progress(e ui.Element, key string, on bool, motion ui.Animation) float32 {
	target := float32(0)
	if on {
		target = 1
	}
	return e.AnimateTo(key, target, motion)
}

// pressable shrinks an element while the pointer holds it, drawn as a pose
// so the view does not rebuild; the target size and layout stay put. With
// reduced motion the framework jumps to the end value.
func pressable(e ui.Element, scale float32) ui.Element {
	var pose ui.Pose
	if e.Pressed() {
		pose.Scale = scale
	}
	return e.AnimatePose(pose, pressMotion)
}
