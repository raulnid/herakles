// Package logfmt writes one human-readable line per event, with a fixed-width
// left zone (time, level, target, labor, position, step) and a "|" before the
// message, so columns line up in kubectl logs and stay greppable in Loki.
package logfmt

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Attribute keys that fill the left zone instead of the message.
const (
	KeyTarget = "target"
	KeyLabor  = "labor"
	KeyPos    = "pos"
	KeyStep   = "step"
)

// sanitize keeps every event on one line and neutralizes control characters
// (including ANSI escapes), Unicode line separators, and BiDi overrides.
func sanitize(s string) string {
	clean := true
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		if isUnsafeLogRune(r) || (r == utf8.RuneError && w == 1) {
			clean = false
			break
		}
		i += w
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				b.WriteString("; ")
				i += 2
				continue
			}
			b.WriteByte(' ')
			i++
			continue
		}
		if s[i] == '\n' {
			b.WriteString("; ")
			i++
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\u0085' || r == '\u2028' || r == '\u2029':
			b.WriteString("; ")
		case isUnsafeLogRune(r):
			b.WriteByte(' ')
		// An invalid byte is written as U+FFFD: raw, 0x9b starts an escape sequence in an 8-bit terminal.
		default:
			b.WriteRune(r)
		}
		i += w
	}
	return b.String()
}

func isUnsafeLogRune(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	// Unicode line/paragraph separators and BiDi formatting controls can forge log lines.
	return r == '\u2028' || r == '\u2029' ||
		r == '\u061c' || r == '\u200e' || r == '\u200f' ||
		(r >= '\u202a' && r <= '\u202e') ||
		(r >= '\u2066' && r <= '\u2069')
}

type Handler struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Leveler
	attrs []slog.Attr
}

func NewHandler(w io.Writer, level slog.Leveler) *Handler {
	return &Handler{mu: &sync.Mutex{}, w: w, level: level}
}

func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	var target, labor, pos, step string
	var rest strings.Builder
	add := func(a slog.Attr) bool {
		switch a.Key {
		case KeyTarget:
			target = sanitize(a.Value.String())
		case KeyLabor:
			labor = sanitize(a.Value.String())
		case KeyPos:
			pos = sanitize(a.Value.String())
		case KeyStep:
			step = sanitize(a.Value.String())
		case "":
		default:
			fmt.Fprintf(&rest, " %s=%s", sanitize(a.Key), sanitize(a.Value.String()))
		}
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)

	line := fmt.Sprintf("%s %-5s %s %s %s %s | %s%s\n",
		r.Time.Format("15:04:05.000"), r.Level, fit(target, 8), fit(labor, 14), fit(pos, 5), fit(step, 22),
		sanitize(r.Message), rest.String())
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, line)
	return err
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &c
}

// WithGroup is a no-op: herakles logs are flat.
func (h *Handler) WithGroup(string) slog.Handler { return h }

// fit pads or truncates s to exactly n runes.
func fit(s string, n int) string {
	if c := utf8.RuneCountInString(s); c <= n {
		return s + strings.Repeat(" ", n-c)
	}
	return string([]rune(s)[:n-1]) + "…"
}
