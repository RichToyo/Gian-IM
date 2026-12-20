package webadmin

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	DefaultLogBufferCapacity = 500
	DefaultLogQueryLimit     = 50
	MaxLogQueryLimit         = 200
)

var (
	rePEMPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reBearerToken   = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/-]+=*`)
	reHeaderSecret  = regexp.MustCompile(`(?i)\b(authorization|cookie|set-cookie|x-csrf-token|x-gian-signature)\s*[:=]\s*[^\s,;]+`)
	reKVSecret      = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:password|passwd|secret|token|totp|recovery|p8_key|private_key|dsn|api_key)[a-z0-9_.-]*)\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
	reMySQLDSN      = regexp.MustCompile(`\b[^\s:@/]+:[^\s@/]+@tcp\([^)]+\)/[^\s,;]+`)
)

// RedactLogText strips PEM private keys, bearer tokens, auth headers, MySQL DSNs,
// and sensitive key-value assignments from free-form log strings.
func RedactLogText(input string) string {
	if input == "" {
		return ""
	}
	out := rePEMPrivateKey.ReplaceAllString(input, "[redacted-private-key]")
	out = reMySQLDSN.ReplaceAllString(out, "[redacted-dsn]")
	out = reBearerToken.ReplaceAllString(out, "${1}[redacted]")
	out = reHeaderSecret.ReplaceAllString(out, "${1}=[redacted]")
	out = reKVSecret.ReplaceAllString(out, "${1}=[redacted]")
	return out
}

// LogBuffer is a thread-safe fixed-capacity ring buffer capturing warn/error server logs.
type LogBuffer struct {
	mu      sync.RWMutex
	entries []ServerLogEntry
	cap     int
	next    int
	count   int
}

// NewLogBuffer creates a ring buffer with the given capacity (default 500).
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = DefaultLogBufferCapacity
	}
	return &LogBuffer{
		entries: make([]ServerLogEntry, capacity),
		cap:     capacity,
	}
}

// Record stores a sanitized warn or error log entry in the ring buffer.
func (b *LogBuffer) Record(entry ServerLogEntry) {
	if b == nil {
		return
	}
	level := strings.ToLower(strings.TrimSpace(entry.Level))
	switch level {
	case "warn", "warning":
		level = "warn"
	case "error", "err":
		level = "error"
	default:
		return
	}
	if entry.Timestamp == "" {
		entry.Timestamp = formatTime(time.Now().UTC())
	}
	entry.Level = level
	entry.Source = RedactLogText(strings.TrimSpace(entry.Source))
	if entry.Source == "" {
		entry.Source = "server"
	}
	entry.Message = RedactLogText(strings.TrimSpace(entry.Message))
	if entry.Detail != nil {
		redacted := RedactLogText(strings.TrimSpace(*entry.Detail))
		if redacted == "" {
			entry.Detail = nil
		} else {
			entry.Detail = &redacted
		}
	}

	b.mu.Lock()
	b.entries[b.next] = entry
	b.next = (b.next + 1) % b.cap
	if b.count < b.cap {
		b.count++
	}
	b.mu.Unlock()
}

// Entries returns captured log entries ordered newest-first, optionally filtered
// by level ("warn" or "error") and clamped to limit in 1..200 (default 50).
func (b *LogBuffer) Entries(level string, limit int) []ServerLogEntry {
	if b == nil {
		return []ServerLogEntry{}
	}
	if limit <= 0 {
		limit = DefaultLogQueryLimit
	}
	if limit > MaxLogQueryLimit {
		limit = MaxLogQueryLimit
	}
	level = strings.ToLower(strings.TrimSpace(level))

	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.count == 0 {
		return []ServerLogEntry{}
	}
	out := make([]ServerLogEntry, 0, min(limit, b.count))
	for i := 0; i < b.count && len(out) < limit; i++ {
		idx := (b.next - 1 - i + b.cap) % b.cap
		item := b.entries[idx]
		if level != "" && item.Level != level {
			continue
		}
		out = append(out, item)
	}
	return out
}

// NewSlogHandler returns a slog.Handler that forwards all logs to next (if non-nil)
// and records warn/error records into the ring buffer with secret redaction.
func (b *LogBuffer) NewSlogHandler(next slog.Handler) slog.Handler {
	return &ringSlogHandler{
		buf:  b,
		next: next,
	}
}

type ringSlogHandler struct {
	buf    *LogBuffer
	next   slog.Handler
	attrs  []slog.Attr
	groups []string
}

func (h *ringSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if level >= slog.LevelWarn {
		return true
	}
	if h.next != nil {
		return h.next.Enabled(ctx, level)
	}
	return false
}

func (h *ringSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn && h.buf != nil {
		level := "warn"
		if r.Level >= slog.LevelError {
			level = "error"
		}
		ts := r.Time
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		source := ""
		if r.PC != 0 {
			frames := runtime.CallersFrames([]uintptr{r.PC})
			frame, _ := frames.Next()
			if frame.File != "" {
				source = fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
			}
		}
		parts := make([]string, 0, len(h.attrs)+r.NumAttrs())
		appendAttr := func(a slog.Attr) {
			a.Value = a.Value.Resolve()
			key := a.Key
			if len(h.groups) > 0 && key != "" {
				key = strings.Join(h.groups, ".") + "." + key
			}
			if key == "source" && source == "" {
				source = strings.TrimSpace(a.Value.String())
				return
			}
			if key == "" {
				return
			}
			if sensitiveKey(key) {
				parts = append(parts, key+"=[redacted]")
				return
			}
			parts = append(parts, fmt.Sprintf("%s=%s", key, RedactLogText(a.Value.String())))
		}
		for _, a := range h.attrs {
			appendAttr(a)
		}
		r.Attrs(func(a slog.Attr) bool {
			appendAttr(a)
			return true
		})
		var detail *string
		if len(parts) > 0 {
			joined := strings.Join(parts, " ")
			detail = &joined
		}
		h.buf.Record(ServerLogEntry{
			Timestamp: formatTime(ts),
			Level:     level,
			Source:    source,
			Message:   r.Message,
			Detail:    detail,
		})
	}
	if h.next != nil && h.next.Enabled(ctx, r.Level) {
		return h.next.Handle(ctx, r)
	}
	return nil
}

func (h *ringSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	merged = append(merged, h.attrs...)
	merged = append(merged, attrs...)
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithAttrs(attrs)
	}
	return &ringSlogHandler{buf: h.buf, next: next, attrs: merged, groups: append([]string(nil), h.groups...)}
}

func (h *ringSlogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := append(append([]string(nil), h.groups...), name)
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithGroup(name)
	}
	return &ringSlogHandler{buf: h.buf, next: next, attrs: append([]slog.Attr(nil), h.attrs...), groups: groups}
}
