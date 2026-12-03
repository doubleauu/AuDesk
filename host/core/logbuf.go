package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxLogLineChars = 512
	maxDiskLogBytes = 5 * 1024 * 1024 // 5 MiB per file, rotates to .prev
)

var (
	reBearerRedact     = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	reJSONSecretRedact = regexp.MustCompile(`(?i)("(?:host_token|enroll_token|token|password|secret|pair_code|probe_key|wg_private_key)"\s*:\s*)"[^"]*"`)
	reSecretRedact     = regexp.MustCompile(`(?i)(token|code|secret|password|private_?key)\s*[:=]\s*[^\s,;]+`)
)

type LogEntry struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Component string `json:"component"`
	Message   string `json:"message"`
}

// LogBuffer keeps a bounded in-memory ring of sanitized log lines and appends
// to a size-rotated disk log file (never storing raw credentials or newlines).
type LogBuffer struct {
	mu       sync.Mutex
	max      int
	entries  []LogEntry
	filePath string
	file     *os.File
	written  int64
}

func NewLogBuffer(maxEntries int, filePath string) *LogBuffer {
	if maxEntries <= 0 {
		maxEntries = 300
	}
	lb := &LogBuffer{
		max:      maxEntries,
		entries:  make([]LogEntry, 0, maxEntries),
		filePath: filePath,
	}
	if filePath != "" {
		lb.openLogFileLocked()
	}
	return lb
}

func (l *LogBuffer) openLogFileLocked() {
	_ = os.MkdirAll(filepath.Dir(l.filePath), 0700)
	if f, err := os.OpenFile(l.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
		l.file = f
		if st, err := f.Stat(); err == nil {
			l.written = st.Size()
		}
	}
}

func SanitizeLogMessage(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
		} else if r >= 32 && r != 127 {
			b.WriteRune(r)
		}
	}
	msg := strings.TrimSpace(b.String())
	msg = reBearerRedact.ReplaceAllString(msg, "${1}[REDACTED]")
	msg = reJSONSecretRedact.ReplaceAllString(msg, `${1}"[REDACTED]"`)
	msg = reSecretRedact.ReplaceAllString(msg, "${1}=[REDACTED]")
	if len(msg) > maxLogLineChars {
		msg = msg[:maxLogLineChars] + "..."
	}
	return msg
}

func (l *LogBuffer) Log(level, component, format string, args ...any) {
	msg := SanitizeLogMessage(fmt.Sprintf(format, args...))
	comp := SanitizeLogMessage(component)
	if len(comp) > 24 {
		comp = comp[:24]
	}
	entry := LogEntry{
		Timestamp: time.Now().Format("2006-01-02 15:04:05"),
		Level:     level,
		Component: comp,
		Message:   msg,
	}
	l.mu.Lock()
	if len(l.entries) >= l.max {
		l.entries = append(l.entries[1:], entry)
	} else {
		l.entries = append(l.entries, entry)
	}
	if l.file != nil {
		if l.written >= maxDiskLogBytes {
			_ = l.file.Close()
			l.file = nil
			l.written = 0
			prevPath := l.filePath + ".prev"
			_ = os.Remove(prevPath)
			if err := os.Rename(l.filePath, prevPath); err != nil {
				// Fallback to truncating the active log file so size never grows unbounded (#34).
				if f, openErr := os.OpenFile(l.filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600); openErr == nil {
					l.file = f
				}
			} else {
				l.openLogFileLocked()
			}
		}
		if l.file != nil {
			n, _ := fmt.Fprintf(l.file, "%s [%s] [%s] %s\n", entry.Timestamp, entry.Level, entry.Component, entry.Message)
			l.written += int64(n)
		}
	}
	l.mu.Unlock()
}

func (l *LogBuffer) Info(component, format string, args ...any) {
	l.Log("INFO", component, format, args...)
}
func (l *LogBuffer) Warn(component, format string, args ...any) {
	l.Log("WARN", component, format, args...)
}
func (l *LogBuffer) Error(component, format string, args ...any) {
	l.Log("ERROR", component, format, args...)
}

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
