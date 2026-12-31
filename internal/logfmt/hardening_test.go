package logfmt

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInvalidUTF8Neutralized(t *testing.T) {
	var buf bytes.Buffer
	// A lone 0x9b is CSI for a terminal in 8-bit mode; a TXT record can carry it.
	slog.New(NewHandler(&buf, slog.LevelInfo)).Info("dns TXT returned [\x9b31mred \xff]")
	if !utf8.ValidString(buf.String()) || !strings.Contains(buf.String(), "31mred") {
		t.Errorf("raw bytes in the log line: %q", buf.String())
	}
}
