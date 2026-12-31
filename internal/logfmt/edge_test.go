package logfmt

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/raulnid/herakles/internal/engine"
)

func TestInterruptedCycleIsNeitherOKNorFailed(t *testing.T) {
	var buf bytes.Buffer
	newObserver(&buf).CycleEnd(engine.CycleReport{Target: "dev", Interrupted: true, Duration: time.Second})
	want := `INFO  dev      (cycle)                                     | == skipped: shutting down`
	if got := lines(&buf)[0]; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"plain é 漢":         "plain é 漢",
		"a\r\nb\nc\rd":      "a; b; c d",
		"\x1b[31mred":       " [31mred",
		"\u009b31mred":      " 31mred",
		"\x9b31mred":        "\ufffd31mred", // a raw C1 byte: a terminal in 8-bit mode runs it
		"cut \xe6\xbc":      "cut \ufffd\ufffd",
		"kept \ufffd":       "kept \ufffd",
		"evil\u202etxt.exe": "evil txt.exe",
		"next\u2028line":    "next; line",
		"":                  "",
	} {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

// A name or a reason must not forge a second line or shift the columns.
func TestHostileTextStaysOnOneLine(t *testing.T) {
	const evil = "x\n15:04:05.000 INFO  prod ok\x1b[2K\u2029"
	var buf bytes.Buffer
	log := slog.New(NewHandler(&buf, slog.LevelInfo))
	o := NewObserver(log)
	o.StepEnd(engine.StepReport{Target: evil, Labor: evil, Step: evil, Status: engine.Failed, Reason: evil, TraceID: "t"})
	o.StepEnd(engine.StepReport{Target: "漢字漢字漢字漢字漢字", Labor: "l", Step: "s", Status: engine.Skipped, Reason: "r"})
	o.LaborEnd(engine.LaborReport{Target: evil, Labor: evil, Status: engine.Failed, FailedStep: evil})
	o.CycleEnd(engine.CycleReport{Target: "dev", Err: errors.New(evil)})
	log.With("k\n", "v\n").WithGroup("g").Info(evil, "err", errors.New(evil))
	out := strings.TrimSuffix(buf.String(), "\n")
	if n := strings.Count(out, "\n"); n != 4 {
		t.Fatalf("%d lines, want 5:\n%s", n+1, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if bar := utf8.RuneCountInString(l[:strings.Index(l, " | ")]); bar != len("15:04:05.000 INFO  ")+8+1+14+1+5+1+22 {
			t.Errorf("the bar moved to column %d: %q", bar, l)
		}
		if strings.ContainsAny(l, "\x1b\u2029") {
			t.Errorf("control characters left: %q", l)
		}
	}
}

func TestLevels(t *testing.T) {
	var buf bytes.Buffer
	o := NewObserver(slog.New(NewHandler(&buf, slog.LevelWarn)))
	o.StepStart(engine.StepReport{Step: "s"})
	o.StepEnd(engine.StepReport{Step: "s"})
	o.StepEnd(engine.StepReport{Step: "skipped", Status: engine.Skipped})
	o.CycleEnd(engine.CycleReport{OK: true})
	o.CycleEnd(engine.CycleReport{Interrupted: true})
	if buf.Len() != 0 {
		t.Errorf("warn logs only failures, got:\n%s", buf.String())
	}
	o.StepEnd(engine.StepReport{Step: "opt", Status: engine.Failed, Optional: true})
	o.CycleEnd(engine.CycleReport{})
	if n := strings.Count(buf.String(), "\n"); n != 2 {
		t.Errorf("%d lines, want the optional and the cycle failure:\n%s", n, buf.String())
	}
}

func TestDurAndRateBoundaries(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "<1ms", time.Millisecond - 1: "<1ms", time.Millisecond: "1ms", time.Second - 1: "1s", time.Second: "1s",
		1234 * time.Millisecond: "1.23s", 2 * time.Minute: "2m0s", -time.Second: "<1ms",
	} {
		if got := Dur(d); got != want {
			t.Errorf("Dur(%d) = %s, want %s", d, got, want)
		}
	}
	for bps, want := range map[float64]string{
		0: "0.0 B/s", 999: "999.0 B/s", 1000: "1.0 kB/s", 1e6: "1.0 MB/s", 1e9: "1.0 GB/s", 5e12: "5000.0 GB/s",
	} {
		if got := Rate(bps); got != want {
			t.Errorf("Rate(%v) = %s, want %s", bps, got, want)
		}
	}
}

func FuzzSanitize(f *testing.F) {
	f.Add("a\r\nb\x1b[0m")
	f.Add("\x9b\u202e\u0085")
	f.Fuzz(func(t *testing.T, s string) {
		got := sanitize(s)
		if !utf8.ValidString(got) || strings.ContainsFunc(got, isUnsafeLogRune) {
			t.Fatalf("sanitize(%q) = %q", s, got)
		}
		if again := sanitize(got); again != got {
			t.Fatalf("sanitize(%q) changes when repeated: %q, %q", s, got, again)
		}
	})
}
