// Command herakles runs multi-step synthetic probes and exposes Prometheus metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/junit"
	"github.com/raulnid/herakles/internal/logfmt"
	"github.com/raulnid/herakles/internal/metrics"
	_ "github.com/raulnid/herakles/internal/modules/dnsstep"
	_ "github.com/raulnid/herakles/internal/modules/httpstep"
	_ "github.com/raulnid/herakles/internal/modules/tcpstep"
)

const usage = `usage:
  herakles run      -config FILE [-once [-report FILE]] [-target NAME] [-log-level LEVEL]
  herakles validate -config FILE
  herakles version`

// version is set at build time: -ldflags "-X main.version=0.2.0".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if args[0] == "version" {
		fmt.Fprintf(stderr, "herakles %s %s\n", version, runtime.Version())
		return 0
	}
	config.DefaultUserAgent = "herakles/" + version + " (synthetic probe)"
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "herakles.yaml", "path to the config file")
	var once *bool
	var level slog.Level
	var target, report *string
	switch args[0] {
	case "run":
		once = fs.Bool("once", false, "run a single cycle and exit 1 if any required step failed")
		target = fs.String("target", "", "run only this target")
		report = fs.String("report", "", "with -once: write a JUnit XML report of every step to this file")
		fs.TextVar(&level, "log-level", slog.LevelInfo, "debug, info, warn or error; warn logs only failures")
	case "validate":
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		// "-once true -target dev" would drop -target and probe every target.
		fmt.Fprintf(stderr, "unexpected argument %q\n%s\n", fs.Arg(0), usage)
		return 2
	}
	if report != nil && *report != "" && !*once {
		fmt.Fprintln(stderr, "-report needs -once")
		return 2
	}

	cfg, err := config.Load(*cfgPath)
	if err == nil && target != nil && *target != "" {
		err = cfg.OnlyTarget(*target)
	}
	if err == nil {
		err = engine.Validate(cfg)
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", *cfgPath, err)
		return 1
	}
	if args[0] == "validate" {
		fmt.Fprintf(stderr, "%s: ok\n", *cfgPath)
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log := slog.New(logfmt.NewHandler(stderr, level))
	slog.SetDefault(log)
	for _, t := range cfg.Targets {
		if t.TLS.InsecureSkipVerify {
			slog.Warn("TLS certificate verification is disabled for target", "target", t.Name) //nolint:gosec // operator config, not user input
		}
	}
	reg := prometheus.NewRegistry()
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "herakles_build_info", Help: "Always 1; labels carry the herakles and Go versions.",
		ConstLabels: prometheus.Labels{"version": version, "goversion": runtime.Version()},
	})
	buildInfo.Set(1)
	reg.MustRegister(buildInfo, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	obs := engine.Observers{logfmt.NewObserver(log), metrics.New(reg)}
	rep := &junit.Report{}
	if *report != "" {
		obs = append(obs, rep)
	}
	e := engine.New(cfg, obs)

	if *once {
		ok := e.Once(ctx)
		if *report != "" {
			if err := writeReport(*report, rep); err != nil {
				slog.Error("cannot write the report", "err", err)
				return 1
			}
		}
		if !ok {
			return 1
		}
		return 0
	}
	return serve(ctx, stop, cfg, reg, func() { e.Run(ctx) })
}

// serve exposes /metrics and /health while runEngine works. /health only says
// the process is alive: probe results must not make Kubernetes restart it.
func serve(ctx context.Context, stop func(), cfg *config.Config, reg *prometheus.Registry, runEngine func()) int {
	mux := http.NewServeMux()
	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{MaxRequestsInFlight: 8})
	mux.Handle("GET /metrics", securityHeaders(metricsHandler))
	mux.Handle("GET /health", securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})))
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	failed := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			failed <- err
			stop()
		}
	}()
	slog.Info(fmt.Sprintf("herakles started: %d targets, %d labors, every %s, metrics on %s", //nolint:gosec // operator config, not user input
		len(cfg.Targets), len(cfg.Labors), cfg.Interval, cfg.Listen))
	runEngine()

	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	select {
	case err := <-failed:
		slog.Error("metrics server: " + err.Error())
		return 1
	default:
		slog.Info("herakles stopped")
		return 0
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func writeReport(path string, rep *junit.Report) error {
	f, err := os.Create(path) //nolint:gosec // the operator's own -report flag
	if err != nil {
		return err
	}
	if err := rep.Write(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
