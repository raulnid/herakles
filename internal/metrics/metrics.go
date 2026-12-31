// Package metrics exposes engine events as Prometheus series.
//
// Every histogram has an exact last-value gauge next to it: probe requests
// take milliseconds, and percentiles interpolated inside a bucket mislead.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/raulnid/herakles/internal/engine"
)

const ns = "herakles"

// buckets span 5ms to about 5 minutes, enough for slow transfers.
var buckets = prometheus.ExponentialBuckets(0.005, 2, 17)

type Metrics struct {
	stepDuration     *prometheus.HistogramVec
	stepLastDuration *prometheus.GaugeVec
	stepSuccess      *prometheus.GaugeVec
	stepSkipped      *prometheus.GaugeVec
	laborSuccess     *prometheus.GaugeVec
	laborLastSuccess *prometheus.GaugeVec
	laborDuration    *prometheus.HistogramVec
	laborLastDur     *prometheus.GaugeVec
	laborFailedStep  *prometheus.GaugeVec
	stepPhase        *prometheus.GaugeVec
	transferRate     *prometheus.GaugeVec
	cycleSuccess     *prometheus.GaugeVec
	certExpiry       *prometheus.GaugeVec
	certNotBefore    *prometheus.GaugeVec
	clientExpiry     *prometheus.GaugeVec
	clientNotBefore  *prometheus.GaugeVec
	stepRuns         *prometheus.CounterVec
	laborRuns        *prometheus.CounterVec
}

var _ engine.Observer = (*Metrics)(nil)

// New creates the series and registers them on reg.
func New(reg prometheus.Registerer) *Metrics {
	step := []string{"target", "labor", "step"}
	labor := []string{"target", "labor"}
	gauge := func(name, help string, labels ...string) *prometheus.GaugeVec {
		g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: name, Help: help}, labels)
		reg.MustRegister(g)
		return g
	}
	hist := func(name, help string, labels ...string) *prometheus.HistogramVec {
		h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: name, Help: help, Buckets: buckets}, labels)
		reg.MustRegister(h)
		return h
	}
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: name, Help: help}, append(labels, "result"))
		reg.MustRegister(c)
		return c
	}
	return &Metrics{
		stepDuration:     hist("step_duration_seconds", "Duration of each step attempt.", step...),
		stepLastDuration: gauge("step_last_duration_seconds", "Exact duration of the last attempt of the step.", step...),
		stepSuccess:      gauge("step_success", "1 if the last attempt of the step passed, 0 if it failed. Includes optional steps.", step...),
		stepSkipped:      gauge("step_skipped", "1 if the step was skipped in its last cycle (mutating step on a safe target, missing input).", step...),
		laborSuccess:     gauge("labor_success", "1 if the last run of the labor passed.", labor...),
		laborLastSuccess: gauge("labor_last_success_timestamp_seconds", "Unix time of the last successful run of the labor.", labor...),
		laborDuration:    hist("labor_duration_seconds", "Duration of each labor run, finally included.", labor...),
		laborLastDur:     gauge("labor_last_duration_seconds", "Exact duration of the last run of the labor.", labor...),
		laborFailedStep:  gauge("labor_failed_step", "1 on the required step that failed the last run of the labor, 0 on the others.", step...),
		stepPhase:        gauge("step_phase_seconds", "Phases of the last network request of the step: dns, connect, tls, wait, transfer, total.", append(step, "phase")...),
		transferRate:     gauge("transfer_bytes_per_second", "Rate of the last upload or download of the step.", append(step, "direction")...),
		cycleSuccess:     gauge("cycle_success", "1 if every required step of the last cycle passed. 0 also when variables could not be resolved.", "target"),
		stepRuns:         counter("step_runs_total", "Step attempts by result: ok, failed or skipped.", step...),
		laborRuns:        counter("labor_runs_total", "Labor runs by result: ok, failed or skipped.", labor...),
		certExpiry:       gauge("tls_cert_expiry_timestamp_seconds", "Unix time of the earliest NotAfter in the server certificate chain seen by the step.", step...),
		certNotBefore:    gauge("tls_cert_not_before_timestamp_seconds", "NotBefore of the same certificate: with the expiry, its lifetime.", step...),
		clientExpiry:     gauge("tls_client_cert_expiry_timestamp_seconds", "Unix time of the NotAfter of the target's mTLS client certificate, as loaded in the last cycle.", "target"),
		clientNotBefore:  gauge("tls_client_cert_not_before_timestamp_seconds", "NotBefore of the target's mTLS client certificate.", "target"),
	}
}

func (m *Metrics) StepStart(engine.StepReport) {}

func (m *Metrics) StepEnd(r engine.StepReport) {
	l := []string{r.Target, r.Labor, r.Step}
	count(m.stepRuns, r.Status, r.Target, r.Labor, r.Step)
	if r.Status == engine.Skipped {
		m.stepSkipped.WithLabelValues(l...).Set(1)
		return
	}
	m.stepSkipped.WithLabelValues(l...).Set(0)
	m.stepDuration.WithLabelValues(l...).Observe(r.Duration.Seconds())
	m.stepLastDuration.WithLabelValues(l...).Set(r.Duration.Seconds())
	m.stepSuccess.WithLabelValues(l...).Set(bool01(r.Status == engine.OK))
	for phase, d := range r.Phases {
		m.stepPhase.WithLabelValues(r.Target, r.Labor, r.Step, phase).Set(d.Seconds())
	}
	for _, t := range r.Transfers {
		m.transferRate.WithLabelValues(r.Target, r.Labor, r.Step, t.Direction).Set(t.BytesPerSecond())
	}
	if r.Cert != nil {
		m.certExpiry.WithLabelValues(l...).Set(float64(r.Cert.NotAfter.Unix()))
		m.certNotBefore.WithLabelValues(l...).Set(float64(r.Cert.NotBefore.Unix()))
	}
}

// LaborEnd leaves the series of a skipped labor untouched: its last success
// timestamp ages, which is what a staleness alert watches.
func (m *Metrics) LaborEnd(r engine.LaborReport) {
	count(m.laborRuns, r.Status, r.Target, r.Labor)
	if r.Status == engine.Skipped {
		return
	}
	l := []string{r.Target, r.Labor}
	m.laborSuccess.WithLabelValues(l...).Set(bool01(r.Status == engine.OK))
	m.laborDuration.WithLabelValues(l...).Observe(r.Duration.Seconds())
	m.laborLastDur.WithLabelValues(l...).Set(r.Duration.Seconds())
	if r.Status == engine.OK {
		m.laborLastSuccess.WithLabelValues(l...).Set(float64(time.Now().Unix()))
	}
	for _, s := range r.Steps {
		m.laborFailedStep.WithLabelValues(r.Target, r.Labor, s).Set(bool01(s == r.FailedStep))
	}
}

func (m *Metrics) CycleEnd(r engine.CycleReport) {
	if !r.Interrupted {
		m.cycleSuccess.WithLabelValues(r.Target).Set(bool01(r.OK))
	}
	// A cert that stops loading keeps its last values, so the alert still fires as it nears expiry.
	if c := r.ClientCert; c != nil {
		m.clientExpiry.WithLabelValues(r.Target).Set(float64(c.NotAfter.Unix()))
		m.clientNotBefore.WithLabelValues(r.Target).Set(float64(c.NotBefore.Unix()))
	}
}

// count increments the series of status and creates the other results at 0:
// rate() cannot see the first failure of a series that is born at 1.
func count(c *prometheus.CounterVec, status engine.Status, labels ...string) {
	labels = append(labels, "")
	for _, s := range []engine.Status{engine.OK, engine.Failed, engine.Skipped} {
		labels[len(labels)-1] = s.String()
		v := c.WithLabelValues(labels...)
		if s == status {
			v.Inc()
		}
	}
}

func bool01(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
