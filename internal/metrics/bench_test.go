package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/module"
)

func BenchmarkStepEnd(b *testing.B) {
	m := New(prometheus.NewRegistry())
	r := engine.StepReport{
		Target: "dev", Labor: "projects", Step: "upload", Duration: 120 * time.Millisecond,
		Phases: map[string]time.Duration{
			"dns": 0, "connect": 0, "tls": 0, "wait": 10 * time.Millisecond, "transfer": time.Millisecond, "total": 120 * time.Millisecond,
		},
		Transfers: []module.Transfer{{Direction: "upload", Bytes: 5 << 20, Duration: 100 * time.Millisecond}},
	}
	b.ReportAllocs()
	for b.Loop() {
		m.StepEnd(r)
	}
}

func BenchmarkLaborEnd(b *testing.B) {
	m := New(prometheus.NewRegistry())
	r := engine.LaborReport{
		Target: "dev", Labor: "projects", Duration: time.Second,
		Steps: []string{"list", "sweep", "upload", "listed", "download", "rename", "delete", "gone", "cleanup"},
	}
	b.ReportAllocs()
	for b.Loop() {
		m.LaborEnd(r)
	}
}
