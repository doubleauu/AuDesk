package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type LogEntry struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Component string `json:"component"`
	Message   string `json:"message"`
}

// LogBuffer keeps a bounded in-memory ring of sanitized log lines and optionally appends to disk.
type LogBuffer struct {
	mu      sync.Mutex
	max     int
	entries []LogEntry
	file    *os.File
}

func NewLogBuffer(maxEntries int, filePath string) *LogBuffer {
	if maxEntries <= 0 {
		maxEntries = 300
	}
	lb := &LogBuffer{
		max:     maxEntries,
		entries: make([]LogEntry, 0, maxEntries),
	}
	if filePath != "" {
		_ = os.MkdirAll(filepath.Dir(filePath), 0700)
		if f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			lb.file = f
		}
	}
	return lb
}

func (l *LogBuffer) Log(level, component, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	entry := LogEntry{
		Timestamp: time.Now().Format("2006-01-02 15:04:05"),
		Level:     level,
		Component: component,
		Message:   msg,
	}
	l.mu.Lock()
	if len(l.entries) >= l.max {
		l.entries = append(l.entries[1:], entry)
	} else {
		l.entries = append(l.entries, entry)
	}
	if l.file != nil {
		_, _ = fmt.Fprintf(l.file, "%s [%s] [%s] %s\n", entry.Timestamp, entry.Level, entry.Component, entry.Message)
	}
	l.mu.Unlock()
}

func (l *LogBuffer) Info(component, format string, args ...any)  { l.Log("INFO", component, format, args...) }
func (l *LogBuffer) Warn(component, format string, args ...any)  { l.Log("WARN", component, format, args...) }
func (l *LogBuffer) Error(component, format string, args ...any) { l.Log("ERROR", component, format, args...) }

func (l *LogBuffer) Entries() []LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]LogEntry, len(l.entries))
	copy(out, l.entries)
	return out
}

func (l *LogBuffer) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
