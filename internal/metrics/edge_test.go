package metrics

import (
	"crypto/x509"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/module"
)

// The last scrape before a restart must not say the target is down, nor turn a
// failed target back to healthy.
func TestInterruptedCycleKeepsTheLastResult(t *testing.T) {
	m := New(prometheus.NewRegistry())
	for _, ok := range []bool{true, false} {
		m.CycleEnd(engine.CycleReport{Target: "dev", OK: ok})
		m.CycleEnd(engine.CycleReport{Target: "dev", Interrupted: true})
		if got := testutil.ToFloat64(m.cycleSuccess.WithLabelValues("dev")); got != bool01(ok) {
			t.Errorf("cycle_success = %v after an interrupted cycle, want the %v of the last full one", got, bool01(ok))
		}
	}
	m.CycleEnd(engine.CycleReport{Target: "new", Interrupted: true})
	if n := testutil.CollectAndCount(m.cycleSuccess); n != 1 {
		t.Errorf("%d targets have a cycle_success, want only the one with a complete cycle", n)
	}
}

// everything feeds m one of each event, so every series exists.
func everything(m *Metrics) {
	cert := &x509.Certificate{NotBefore: time.Unix(1, 0), NotAfter: time.Unix(2, 0)}
	m.StepEnd(engine.StepReport{Target: "t", Labor: "l", Step: "s", Duration: time.Second, Cert: cert,
		Phases: map[string]time.Duration{"total": time.Second}, Transfers: []module.Transfer{{Direction: "upload", Bytes: 1, Duration: time.Second}}})
	m.LaborEnd(engine.LaborReport{Target: "t", Labor: "l", Steps: []string{"s"}})
	m.CycleEnd(engine.CycleReport{Target: "t", OK: true, ClientCert: cert})
}

func TestDocumentedMetricsExist(t *testing.T) {
	reg := prometheus.NewRegistry()
	everything(New(reg))
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	exists := map[string]bool{"herakles_build_info": true} // registered by the command
	for _, mf := range mfs {
		exists[mf.GetName()] = true
	}
	read := func(file string) string {
		b, err := os.ReadFile("../../" + file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	table := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\| (?:gauge|counter|histogram) ").FindAllStringSubmatch(read("docs/metrics.md"), -1) {
		table["herakles_"+m[1]] = true
	}
	for name := range table {
		if !exists[name] {
			t.Errorf("docs/metrics.md describes %s, which is not exported", name)
		}
	}
	for name := range exists {
		if !table[name] {
			t.Errorf("%s is not in the table of docs/metrics.md", name)
		}
	}

	used := regexp.MustCompile(`herakles_[a-z_]*[a-z]\b`)
	for _, file := range []string{"examples/kubernetes/monitoring/prometheusrule.yaml", "examples/kubernetes/monitoring/dashboard.json", "docs/metrics.md", "README.md"} {
		names := used.FindAllString(read(file), -1)
		if len(names) == 0 {
			t.Errorf("%s: no metric found", file)
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "_bucket"), "_count"), "_sum")
			if !exists[name] && !exists[base] && !slices.ContainsFunc(slices.Collect(maps.Keys(exists)), func(n string) bool { return strings.HasPrefix(n, name+"_") }) {
				t.Errorf("%s uses %s, which is not exported", file, name)
			}
		}
	}
}

// rate() cannot see the first failure of a series born at 1.
func TestResultsStartAtZero(t *testing.T) {
	m := New(prometheus.NewRegistry())
	m.StepEnd(engine.StepReport{Target: "t", Labor: "l", Step: "s", Status: engine.Skipped})
	m.LaborEnd(engine.LaborReport{Target: "t", Labor: "l", Status: engine.Failed, FailedStep: "s"})
	for result, want := range map[string][2]float64{"ok": {0, 0}, "failed": {0, 1}, "skipped": {1, 0}} {
		steps, labors := testutil.ToFloat64(m.stepRuns.WithLabelValues("t", "l", "s", result)), testutil.ToFloat64(m.laborRuns.WithLabelValues("t", "l", result))
		if got := [2]float64{steps, labors}; got != want {
			t.Errorf("%s: steps, labors = %v, want %v", result, got, want)
		}
	}
	if n := testutil.CollectAndCount(m.stepRuns); n != 3 {
		t.Errorf("%d step series, want one per result", n)
	}
}

func TestRecoveryClearsTheFailedStep(t *testing.T) {
	m := New(prometheus.NewRegistry())
	steps := []string{"a", "b"}
	m.LaborEnd(engine.LaborReport{Target: "t", Labor: "l", Status: engine.Failed, FailedStep: "b", Steps: steps})
	m.LaborEnd(engine.LaborReport{Target: "t", Labor: "l", Status: engine.Skipped, Steps: steps})
	if got := testutil.ToFloat64(m.laborFailedStep.WithLabelValues("t", "l", "b")); got != 1 {
		t.Errorf("a skipped labor changed the failed step to %v", got)
	}
	m.LaborEnd(engine.LaborReport{Target: "t", Labor: "l", Steps: steps})
	for _, s := range steps {
		if got := testutil.ToFloat64(m.laborFailedStep.WithLabelValues("t", "l", s)); got != 0 {
			t.Errorf("failed_step{%s} = %v after a passing run", s, got)
		}
	}
	if age := time.Since(time.Unix(int64(testutil.ToFloat64(m.laborLastSuccess.WithLabelValues("t", "l"))), 0)); age > time.Minute {
		t.Errorf("last success was %s ago", age)
	}
}
