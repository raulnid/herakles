package logfmt

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/module"
)

// BenchmarkStep logs the start and the end of one step.
func BenchmarkStep(b *testing.B) {
	o := NewObserver(slog.New(NewHandler(io.Discard, slog.LevelInfo)))
	base := engine.StepReport{
		Target: "dev", Labor: "projects", Step: "upload", Description: "Upload a 5 MiB zip of random content",
		N: 3, Total: 8, Needs: []string{"base_url", "token"}, TraceID: "0af7651916cd43dd8448eb211c80319c",
	}
	ok := base
	ok.Duration, ok.Captured = 120*time.Millisecond, []string{"project_id", "upload"}
	ok.Transfers = []module.Transfer{{Direction: "upload", Bytes: 5 << 20, Duration: 100 * time.Millisecond}}
	failed := base
	failed.Status, failed.Duration = engine.Failed, 1020*time.Millisecond
	failed.Reason = `status 502, want [201]; body: {"error":"upstream timeout while storing the uploaded project file"}`
	for name, end := range map[string]engine.StepReport{"ok": ok, "failed": failed} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				o.StepStart(base)
				o.StepEnd(end)
			}
		})
	}
}
