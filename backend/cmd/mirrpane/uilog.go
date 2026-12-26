package main

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// uiLog is the rotating file behind the UI process's standard logger. Release
// builds are linked with -H windowsgui, so stderr goes nowhere visible; without
// this file messages such as a missing tray icon or a failed window-placement
// save were silently lost.
type uiLog struct {
	mu          sync.Mutex
	file        *os.File
	limit, size int64
}

func openUILog(path string, limit int64) (*uiLog, error) {
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		rotated := path + ".1"
		if err := os.Remove(rotated); err == nil || os.IsNotExist(err) {
			if err := os.Rename(path, rotated); err != nil {
				_ = os.Rename(path, fmt.Sprintf("%s.%d", path, time.Now().Unix()))
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &uiLog{file: f, limit: limit}, nil
}

func (l *uiLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	want := len(p)
	if capLine := min(l.limit, 8<<10); int64(want) > capLine {
		p = append(append([]byte(nil), p[:capLine-1]...), '\n')
	}
	if l.size+int64(len(p)) > l.limit {
		if _, err := l.file.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		if err := l.file.Truncate(0); err != nil {
			return 0, err
		}
		l.size = 0
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	if err != nil {
		return n, err
	}
	return want, nil
}

func (l *uiLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}
