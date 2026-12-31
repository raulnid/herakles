package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/logfmt"
	"github.com/raulnid/herakles/internal/metrics"
)

// BenchmarkJourney is one whole cycle of both example targets over loopback,
// mock API included: 5 MiB up, 5 MiB down and about 20 small requests.
func BenchmarkJourney(b *testing.B) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler)) // the mock logs every request
	defer slog.SetDefault(old)
	srv := httptest.NewServer(newServer("demo-api-key"))
	defer srv.Close()
	log := slog.New(logfmt.NewHandler(io.Discard, slog.LevelInfo))
	e := engine.New(loadExample(b, srv.URL), engine.Observers{logfmt.NewObserver(log), metrics.New(prometheus.NewRegistry())})
	b.ReportAllocs()
	for b.Loop() {
		if !e.Once(context.Background()) {
			b.Fatal("cycle failed")
		}
	}
}

// BenchmarkStartup is what run and validate do before the first cycle.
func BenchmarkStartup(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		cfg, err := config.Load("../herakles.yaml")
		if err != nil {
			b.Fatal(err)
		}
		if err := engine.Validate(cfg); err != nil {
			b.Fatal(err)
		}
		engine.New(cfg, nil)
	}
}
