package server

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// LogRing keeps the newest log records in memory for GET /api/v1/logs.
// Wrap the process's slog handler with NewTeeHandler to fill it.
type LogRing struct {
	mu     sync.Mutex
	recs   []LogRecord
	next   int
	full   bool
	redact []string
}

type LogRecord struct {
	Time  time.Time      `json:"time"`
	Level string         `json:"level"`
	Msg   string         `json:"msg"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// LogRingSize is how many records the ring holds.
const LogRingSize = 5000

func NewLogRing(n int) *LogRing { return &LogRing{recs: make([]LogRecord, n)} }

// Redact makes the ring replace secret with "[redacted]" in every record it
// stores from now on (stdout is untouched).
func (r *LogRing) Redact(secret string) {
	if secret == "" {
		return
	}
	r.mu.Lock()
	if !slices.Contains(r.redact, secret) {
		r.redact = append(r.redact, secret)
	}
	r.mu.Unlock()
}

func (r *LogRing) scrub(s string) string {
	for _, x := range r.redact {
		s = strings.ReplaceAll(s, x, "[redacted]")
	}
	return s
}

func (r *LogRing) add(rec LogRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec.Msg = r.scrub(rec.Msg)
	for k, v := range rec.Attrs {
		if s, ok := v.(string); ok {
			rec.Attrs[k] = r.scrub(s)
		}
	}
	r.recs[r.next] = rec
	r.next = (r.next + 1) % len(r.recs)
	if r.next == 0 {
		r.full = true
	}
}

// Records returns records at or after since and at or above min, oldest
// first, at most limit (the newest ones) if limit > 0.
func (r *LogRing) Records(since time.Time, min slog.Level, limit int) []LogRecord {
	r.mu.Lock()
	var all []LogRecord
	if r.full {
		all = append(all, r.recs[r.next:]...)
	}
	all = append(all, r.recs[:r.next]...)
	r.mu.Unlock()
	out := []LogRecord{}
	for _, rec := range all {
		var lv slog.Level
		_ = lv.UnmarshalText([]byte(rec.Level))
		if rec.Time.Before(since) || lv < min {
			continue
		}
		out = append(out, rec)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// NewTeeHandler passes records to next and also stores them in ring.
func NewTeeHandler(next slog.Handler, ring *LogRing) slog.Handler {
	return &teeHandler{next: next, ring: ring}
}

type teeHandler struct {
	next   slog.Handler
	ring   *LogRing
	attrs  []slog.Attr
	groups []string
}

func (h *teeHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *teeHandler) Handle(ctx context.Context, rec slog.Record) error {
	attrs := map[string]any{}
	prefix := strings.Join(h.groups, ".")
	put := func(a slog.Attr) {
		k := a.Key
		if prefix != "" {
			k = prefix + "." + k
		}
		attrs[k] = attrValue(a.Value)
	}
	for _, a := range h.attrs {
		put(a)
	}
	rec.Attrs(func(a slog.Attr) bool { put(a); return true })
	if len(attrs) == 0 {
		attrs = nil
	}
	h.ring.add(LogRecord{Time: rec.Time, Level: rec.Level.String(), Msg: rec.Message, Attrs: attrs})
	return h.next.Handle(ctx, rec)
}

func attrValue(v slog.Value) any {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindGroup:
		m := map[string]any{}
		for _, a := range v.Group() {
			m[a.Key] = attrValue(a.Value)
		}
		return m
	default:
		return v.String()
	}
}

func (h *teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), as...)
	c.next = h.next.WithAttrs(as)
	return &c
}

func (h *teeHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.groups = append(append([]string{}, h.groups...), name)
	c.next = h.next.WithGroup(name)
	return &c
}
