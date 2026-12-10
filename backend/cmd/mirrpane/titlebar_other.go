//go:build !windows

package main

// applyTitleBarColors is a no-op outside Windows: the caption follows the
// system's appearance there.
func applyTitleBarColors(caption, text uint32, dark bool) {}
