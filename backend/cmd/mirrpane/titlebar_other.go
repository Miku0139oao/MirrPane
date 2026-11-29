//go:build !windows

package main

// applyDarkTitleBar is a no-op outside Windows: the caption follows the
// system's appearance there.
func applyDarkTitleBar() {}
