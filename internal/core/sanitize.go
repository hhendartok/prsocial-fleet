package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reAPITokenQuery = regexp.MustCompile(`(?i)(api_token=)([^&\s"']+)`)
	rePRSAToken     = regexp.MustCompile(`prsa_[A-Za-z0-9_\-]+`)
	reCookieSecret  = regexp.MustCompile(`(?i)(sessionid|csrftoken|rur|ig_did|ds_user_id|mid|password|pass)=([^;\s,"'&]+)`)
	reProxyAuth     = regexp.MustCompile(`(?i)(https?://|socks5://)([^:@/\s]+):([^@/\s]+)@`)
	reAuthHeader    = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?)(bearer\s+\S+|basic\s+\S+|\S+)`)
)

// Sanitize strips API tokens, Instagram cookies, proxy credentials, and Authorization headers.
func Sanitize(s string) string {
	if s == "" {
		return ""
	}
	s = reAPITokenQuery.ReplaceAllString(s, "${1}[REDACTED]")
	s = rePRSAToken.ReplaceAllString(s, "prsa_[REDACTED]")
	s = reCookieSecret.ReplaceAllString(s, "${1}=[REDACTED]")
	s = reProxyAuth.ReplaceAllString(s, "${1}[REDACTED]:[REDACTED]@")
	s = reAuthHeader.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

// MaskToken returns a safe masked preview of an API token (never reveals secret material).
func MaskToken(token string) string {
	t := strings.TrimSpace(token)
	if t == "" {
		return ""
	}
	if strings.HasPrefix(t, "prsa_") {
		if len(t) <= 9 {
			return "prsa_****"
		}
		return "prsa_****" + t[len(t)-4:]
	}
	if len(t) <= 4 {
		return "****"
	}
	return "****" + t[len(t)-4:]
}

// StreamEvent is pushed over the SSE EventBus to connected dashboard clients.
type StreamEvent struct {
	Type      string    `json:"type"` // log | assignment | kpi | account | mock
	Timestamp time.Time `json:"ts"`
	Payload   any       `json:"payload"`
}

// EventBus is a non-blocking bounded fan-out hub for SSE subscribers.
type EventBus struct {
	mu          sync.RWMutex
	subscribers map[chan StreamEvent]struct{}
	bufSize     int
}

func NewEventBus(bufSize int) *EventBus {
	if bufSize <= 0 {
		bufSize = 128
	}
	return &EventBus{
		subscribers: make(map[chan StreamEvent]struct{}),
		bufSize:     bufSize,
	}
}

func (b *EventBus) Subscribe() (<-chan StreamEvent, func()) {
	ch := make(chan StreamEvent, b.bufSize)
	b.mu.Lock()
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		if _, ok := b.subscribers[ch]; ok {
			delete(b.subscribers, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
	return ch, cancel
}

func (b *EventBus) Publish(ev StreamEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subscribers {
		select {
		case ch <- ev:
		default:
			// Non-blocking: drop for slow clients so workers never stall.
		}
	}
}

func (b *EventBus) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}

// EventSink writes sanitized logs to SQLite.
type EventSink interface {
	InsertEventLog(ctx context.Context, entry EventLog) (int64, error)
}

// Logger emits sanitized structured logs to stdout, SQLite event_logs, and SSE EventBus.
type Logger struct {
	slog *slog.Logger
	bus  *EventBus
	sink EventSink
}

func NewLogger(level string, bus *EventBus, sink EventSink) *Logger {
	lvl := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})
	return &Logger{
		slog: slog.New(h),
		bus:  bus,
		sink: sink,
	}
}

func (l *Logger) Emit(ctx context.Context, level, component, eventCode, msg string, accountID, orderID *int64, meta map[string]any) {
	cleanMsg := Sanitize(msg)
	metaJSON := "{}"
	if len(meta) > 0 {
		cleanMeta := make(map[string]any, len(meta))
		for k, v := range meta {
			if s, ok := v.(string); ok {
				cleanMeta[k] = Sanitize(s)
			} else {
				cleanMeta[k] = v
			}
		}
		if b, err := json.Marshal(cleanMeta); err == nil {
			metaJSON = Sanitize(string(b))
		}
	}

	entry := EventLog{
		TS:        time.Now().UTC(),
		Level:     level,
		Component: component,
		AccountID: accountID,
		OrderID:   orderID,
		EventCode: eventCode,
		Message:   cleanMsg,
		MetaJSON:  metaJSON,
	}

	switch level {
	case "error":
		l.slog.Error(cleanMsg, "component", component, "code", eventCode)
	case "warn":
		l.slog.Warn(cleanMsg, "component", component, "code", eventCode)
	default:
		l.slog.Info(cleanMsg, "component", component, "code", eventCode)
	}

	if l.sink != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if id, err := l.sink.InsertEventLog(ctx, entry); err == nil {
			entry.ID = id
		}
	}
	if l.bus != nil {
		l.bus.Publish(StreamEvent{
			Type:      "log",
			Timestamp: entry.TS,
			Payload:   entry,
		})
	}
}

func (l *Logger) Info(ctx context.Context, component, code, msg string, meta map[string]any) {
	l.Emit(ctx, "info", component, code, msg, nil, nil, meta)
}

func (l *Logger) Warn(ctx context.Context, component, code, msg string, meta map[string]any) {
	l.Emit(ctx, "warn", component, code, msg, nil, nil, meta)
}

func (l *Logger) Error(ctx context.Context, component, code, msg string, meta map[string]any) {
	l.Emit(ctx, "error", component, code, msg, nil, nil, meta)
}
