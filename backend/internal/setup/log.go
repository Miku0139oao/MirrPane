//go:build windows

package setup

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Logger writes the /LOG= file. All methods are safe on a nil Logger, so the
// engine can log unconditionally when no log file was requested.
type Logger struct {
	mu sync.Mutex
	w  io.Writer
	c  io.Closer
}

// OpenLogger opens path for writing (truncating an existing log). On error it
// returns a Logger that writes nowhere.
func OpenLogger(path string) *Logger {
	if strings.TrimSpace(path) == "" {
		return &Logger{}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return &Logger{}
	}
	l := &Logger{w: f, c: f}
	l.Printf("MirrPane setup log: %s", time.Now().Format(time.RFC3339))
	return l
}

// Printf appends one timestamped line.
func (l *Logger) Printf(format string, args ...any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return
	}
	_, _ = fmt.Fprintf(l.w, "%s %s\r\n", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, args...))
}

// Close closes the log file, if any.
func (l *Logger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c != nil {
		_ = l.c.Close()
		l.c = nil
		l.w = nil
	}
}

// UserError is a failure the UI shows to the user. Key names the message so
// the MyGo windows can localize it; Msg is the English text used in logs and
// headless runs. Arg carries the offending path, if any.
type UserError struct {
	Key string
	Arg string
	Msg string
	Err error
}

func (e *UserError) Error() string {
	if e.Err != nil && e.Msg == "" {
		return e.Err.Error()
	}
	return e.Msg
}

func (e *UserError) Unwrap() error { return e.Err }

func userErr(key, arg, format string, args ...any) *UserError {
	return &UserError{Key: key, Arg: arg, Msg: fmt.Sprintf(format, args...)}
}

// User-facing error keys.
const (
	ErrKeyCloseFailed  = "closeFailed"
	ErrKeyVcamRename   = "vcamRenameFailed"
	ErrKeyExtract      = "extractFailed"
	ErrKeyShortcut     = "shortcutFailed"
	ErrKeyRegistry     = "registryFailed"
	ErrKeyManifest     = "manifestFailed"
	ErrKeyInstallDir   = "installDirInvalid"
	ErrKeyUninstaller  = "uninstallerFailed"
	ErrKeyDeleteFailed = "deleteFailed"
)
