package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	daemonLogMaxBytes     = 128 * 1024 // 128 KiB per log file (+ .1 rotation = 256 KiB max)
	daemonLogDefaultTailB = 48 * 1024  // 48 KiB default snapshot returned via debug_get_log
)

// DaemonLogger provides bounded rotating file logging (<dataDir>/daemon.log) mirrored to stderr/journald,
// with a runtime-togglable verbose (DEBUG) mode.
type DaemonLogger struct {
	mu      sync.Mutex
	file    string
	verbose atomic.Bool
}

var dlog = &DaemonLogger{}

// Configure updates the logger's output file path and verbose flag safely at runtime.
func (l *DaemonLogger) Configure(dataDir string, verbose bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if dataDir != "" {
		_ = os.MkdirAll(dataDir, 0o755)
		l.file = filepath.Join(dataDir, "daemon.log")
	} else {
		l.file = ""
	}
	l.mu.Unlock()
	l.verbose.Store(verbose)
}

// InitDaemonLogger configures the process-wide daemon logger to write into <dataDir>/daemon.log.
func InitDaemonLogger(dataDir string, verbose bool) *DaemonLogger {
	dlog.Configure(dataDir, verbose)
	return dlog
}

// NewDaemonLogger creates a standalone rotating logger (used by both production main and tests).
func NewDaemonLogger(dataDir string, verbose bool) *DaemonLogger {
	l := &DaemonLogger{}
	if dataDir != "" {
		_ = os.MkdirAll(dataDir, 0o755)
		l.file = filepath.Join(dataDir, "daemon.log")
	}
	l.verbose.Store(verbose)
	return l
}

// SetVerbose toggles DEBUG-level logging at runtime.
func (l *DaemonLogger) SetVerbose(on bool) {
	if l == nil {
		return
	}
	l.verbose.Store(on)
}

// Verbose reports whether DEBUG-level logging is enabled.
func (l *DaemonLogger) Verbose() bool {
	if l == nil {
		return false
	}
	return l.verbose.Load()
}

// Infof logs an informational lifecycle event.
func (l *DaemonLogger) Infof(format string, args ...interface{}) {
	l.emit("INFO", format, args...)
}

// Warnf logs a recoverable warning or rejected request.
func (l *DaemonLogger) Warnf(format string, args ...interface{}) {
	l.emit("WARN", format, args...)
}

// Errorf logs an error condition.
func (l *DaemonLogger) Errorf(format string, args ...interface{}) {
	l.emit("ERROR", format, args...)
}

// Debugf logs verbose diagnostic detail ONLY when verbose mode is enabled.
func (l *DaemonLogger) Debugf(format string, args ...interface{}) {
	if l == nil || !l.verbose.Load() {
		return
	}
	l.emit("DEBUG", format, args...)
}

func (l *DaemonLogger) emit(level, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("[%s] %s", level, msg)
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == "" {
		return
	}
	if st, err := os.Stat(l.file); err == nil && st.Size() >= daemonLogMaxBytes {
		_ = os.Rename(l.file, l.file+".1")
	}
	f, err := os.OpenFile(l.file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	line := fmt.Sprintf("%s %s %s\n", time.Now().UTC().Format(time.RFC3339), level, msg)
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// ReadTail returns up to maxBytes of the most recent daemon log output (combining .1 and current file).
func (l *DaemonLogger) ReadTail(maxBytes int) string {
	if l == nil {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = daemonLogDefaultTailB
	}
	l.mu.Lock()
	logPath := l.file
	l.mu.Unlock()
	if logPath == "" {
		return ""
	}

	var combined []byte
	if prev, err := os.ReadFile(logPath + ".1"); err == nil && len(prev) > 0 {
		combined = append(combined, prev...)
	}
	if cur, err := os.ReadFile(logPath); err == nil && len(cur) > 0 {
		combined = append(combined, cur...)
	}
	if len(combined) == 0 {
		return ""
	}
	if len(combined) <= maxBytes {
		return string(combined)
	}
	tail := combined[len(combined)-maxBytes:]
	// Align cleanly to the first complete newline so we don't slice mid-line.
	for i := 0; i < len(tail); i++ {
		if tail[i] == '\n' {
			return string(tail[i+1:])
		}
	}
	return string(tail)
}
