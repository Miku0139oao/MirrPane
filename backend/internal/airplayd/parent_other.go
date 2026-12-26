//go:build !windows

package airplayd

// watchParent is a no-op where the UI does not run the sidecar as a child.
func watchParent(pid int) (<-chan struct{}, error) { return nil, nil }

// hasConsole reports whether stderr is a terminal.
func hasConsole() bool { return true }
