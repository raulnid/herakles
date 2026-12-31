package engine

import (
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"regexp"
	"slices"
	"time"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/tmpl"
	"github.com/raulnid/herakles/internal/vars"
)

// maxItems bounds foreach: the list usually comes from a response, and 1 MiB of
// JSON holds half a million items, each worth a request.
const maxItems = 1000

// run is the state of one cycle of one target. Nothing survives the cycle.
type run struct {
	e      *Engine
	target config.Target
	stop   context.Context // ends on shutdown, also while cleanup goes on
	vars   *vars.Vars
	cycle  map[string]any
	client *http.Client
	// unavailable holds outputs of skipped steps: steps that need them are
	// skipped too instead of failing.
	unavailable map[string]bool
	// leftover holds what failed mutating steps captured, such as the id of a
	// resource whose creation then failed an assert. Only cleanup sees it.
	leftover map[string]vars.Value
	traceID  string // of the labor running now; labors of a target run in sequence
}

// cycle runs every labor of one target once and reports whether all required
// steps passed.
func (e *Engine) cycle(ctx context.Context, t config.Target) bool {
	start := time.Now()
	v, err := vars.Resolve(e.cfg.Vars, t.Vars)
	client, cerr := newClientWithCache(t.TLS, e.tls)
	if err = errors.Join(err, cerr); err != nil {
		if v != nil {
			err = errors.New(v.RedactError(err.Error()))
		}
		e.obs.CycleEnd(CycleReport{Target: t.Name, Err: err, Duration: time.Since(start)})
		return false
	}
	r := &run{
		e: e, target: t, stop: ctx, vars: v,
		cycle:       map[string]any{"id": randomHex(4), "start": start.Unix()},
		client:      client,
		unavailable: map[string]bool{},
		leftover:    map[string]vars.Value{},
	}
	defer r.client.CloseIdleConnections()

	ok, interrupted := true, false
	var stoppedBy string
	for i := range e.cfg.Labors {
		l := &e.cfg.Labors[i]
		if l.Finalizer {
			continue
		}
		reason := ""
		switch {
		case stoppedBy != "":
			reason = fmt.Sprintf("labor %q failed", stoppedBy)
		case ctx.Err() != nil:
			reason, interrupted = "shutting down", true
		}
		if reason != "" {
			e.obs.LaborEnd(LaborReport{Target: t.Name, Labor: l.Name, Status: Skipped, Reason: reason, Steps: e.names[l]})
			continue
		}
		switch r.labor(ctx, l) {
		case Failed:
			ok, stoppedBy = false, l.Name
		case Skipped:
			interrupted = true
		}
	}
	// Finalizers (logout and the like) run whatever happened, even on shutdown.
	for i := range e.cfg.Labors {
		if l := &e.cfg.Labors[i]; l.Finalizer && r.labor(context.WithoutCancel(ctx), l) == Failed {
			ok = false
		}
	}
	rep := CycleReport{Target: t.Name, OK: ok && !interrupted, Interrupted: ok && interrupted, Duration: time.Since(start)}
	if certs := client.Transport.(*http.Transport).TLSClientConfig.Certificates; len(certs) > 0 {
		rep.ClientCert = certs[0].Leaf // parsed by LoadX509KeyPair
	}
	e.obs.CycleEnd(rep)
	return rep.OK
}

func (r *run) labor(ctx context.Context, l *config.Labor) Status {
	start := time.Now()
	r.traceID = randomHex(16)
	rep := LaborReport{Target: r.target.Name, Labor: l.Name, Steps: r.e.names[l]}
	for i := range l.Steps {
		s := &l.Steps[i]
		sr := r.step(ctx, l, s, i+1, len(l.Steps), l.Finalizer)
		if sr.Status == Failed && !s.Optional {
			rep.Status, rep.FailedStep, rep.Reason = Failed, s.Name, sr.Reason
			break
		}
	}
	// finally is a labor-level defer: it runs on failure and on shutdown.
	for i := range l.Finally {
		s := &l.Finally[i]
		sr := r.step(context.WithoutCancel(ctx), l, s, 0, 0, true)
		if sr.Status == Failed && !s.Optional && rep.Status == OK {
			rep.Status, rep.FailedStep, rep.Reason = Failed, s.Name, sr.Reason
		}
	}
	if rep.Status == OK && ctx.Err() != nil {
		rep.Status, rep.Reason = Skipped, "shutting down"
	}
	rep.Duration = time.Since(start)
	r.e.obs.LaborEnd(rep)
	return rep.Status
}

// step runs one step. lenient steps (finally, finalizers) are skipped instead
// of failed when a variable is undefined: there is nothing to clean up.
func (r *run) step(ctx context.Context, l *config.Labor, s *config.Step, n, total int, lenient bool) StepReport {
	rep := StepReport{
		Target: r.target.Name, Labor: l.Name, Step: s.Name, Description: s.Description,
		N: n, Total: total, Finally: n == 0, Optional: s.Optional, Needs: r.e.needs[s], TraceID: r.traceID,
	}
	end := func(st Status, reason string) StepReport {
		rep.Status, rep.Reason = st, reason
		r.e.obs.StepEnd(rep)
		return rep
	}

	m, ok := module.Get(s.Module)
	if !ok {
		return end(Failed, fmt.Sprintf("unknown module %q", s.Module))
	}
	skip := func(reason string) StepReport {
		for _, name := range r.e.outputs[s] {
			r.unavailable[name] = true
		}
		return end(Skipped, reason)
	}
	if r.target.Safe && s.Mutating {
		return skip("mutating step on a safe target")
	}
	if ctx.Err() != nil {
		return skip("shutting down")
	}

	if !lenient {
		// The variable may still hold an older value, which is not what this step is about.
		for _, name := range r.e.needs[s] {
			if r.unavailable[name] {
				return skip(fmt.Sprintf("needs %q, which was not set", name))
			}
		}
	}
	v := r.vars
	if lenient && len(r.leftover) > 0 {
		v = v.Clone()
		for name, val := range r.leftover {
			v.Set(name, val)
		}
	}
	data := map[string]any{"vars": v.Data(), "target": r.target.Name, "cycle": r.cycle}
	items := []any{nil}
	if s.Foreach != "" {
		list, ok := v.Get(s.Foreach)
		if !ok && lenient {
			return skip(fmt.Sprintf("needs %q, which was not set", s.Foreach))
		}
		if items, ok = list.Raw.([]any); !ok {
			return end(Failed, fmt.Sprintf("foreach: variable %q is not a list", s.Foreach))
		}
	}

	// Each item is run under its own timeout (and retry policy, if set); the
	// first failure ends the step. Phases and transfers are those of the last
	// attempt.
	attempts := 1
	baseDelay := config.DefaultRetryDelay
	var maxDelay time.Duration
	if s.Retry != nil {
		attempts = max(s.Retry.Attempts, 1)
		if s.Retry.Delay != nil {
			baseDelay = *s.Retry.Delay
		}
		maxDelay = s.Retry.MaxDelay
	}

	var t0 time.Time
	for i, item := range items {
		if i == maxItems {
			return end(Failed, fmt.Sprintf("foreach: %q has %d items, stopped after the first %d", s.Foreach, len(items), maxItems))
		}
		where := ""
		if s.Foreach != "" {
			data["item"] = item
			where = fmt.Sprintf("item %d of %d: ", i+1, len(items))
		}
		rendered, err := tmpl.Render(&s.Config, data)
		if undef := (*tmpl.UndefinedError)(nil); errors.As(err, &undef) && lenient {
			return skip(fmt.Sprintf("needs %q, which was not set", undef.Name))
		}
		if err != nil {
			return end(Failed, v.RedactError(where+err.Error()))
		}

		curDelay := baseDelay
		for attempt := 1; attempt <= attempts; attempt++ {
			cfg := m.NewConfig()
			// Unknown fields were rejected by Validate at startup; skip the strict round-trip here.
			if err := rendered.Decode(cfg); err != nil {
				return end(Failed, v.RedactError(where+"config: "+maskYAMLCuts(v, err.Error())))
			}
			timeout := r.e.cfg.StepTimeout
			if tr, ok := m.(module.BulkTransfer); ok && tr.IsTransfer(cfg) {
				timeout = r.e.cfg.TransferTimeout
			}
			if s.Timeout > 0 {
				timeout = s.Timeout
			}
			if i == 0 && attempt == 1 {
				r.e.obs.StepStart(rep)
				t0 = time.Now()
			}

			res, sctxErr := r.attempt(ctx, m, cfg, v, timeout)
			rep.Duration, rep.Phases, rep.Transfers, rep.Cert = time.Since(t0), res.Phases, res.Transfers, res.Cert

			if res.Err == nil {
				for name, val := range res.Captured {
					r.vars.Set(name, val)
					delete(r.unavailable, name)
					delete(r.leftover, name)
					if !slices.Contains(rep.Captured, name) {
						rep.Captured = append(rep.Captured, name)
					}
				}
				break
			}
			if s.Mutating { // any other step had no effect to undo, and its assert may guard the cleanup
				maps.Copy(r.leftover, res.Captured)
			}
			if attempt < attempts && r.wait(curDelay) {
				if maxDelay > 0 && curDelay > 0 {
					if curDelay > maxDelay/2 {
						curDelay = maxDelay
					} else {
						curDelay *= 2
					}
				}
				continue
			}
			if ctx.Err() != nil {
				// Interrupted by shutdown, not a real failure of the target.
				return skip("shutting down")
			}
			attemptInfo := ""
			if attempt > 1 {
				attemptInfo = fmt.Sprintf("after %d attempts: ", attempt)
			}
			if errors.Is(sctxErr, context.DeadlineExceeded) {
				return end(Failed, v.RedactError(fmt.Sprintf("%s%stimeout after %s: %v", where, attemptInfo, timeout, res.Err)))
			}
			return end(Failed, v.RedactError(where+attemptInfo+res.Err.Error()))
		}
	}
	slices.Sort(rep.Captured)
	return end(OK, "")
}

// wait sleeps before the next attempt and reports whether to make it: a
// shutdown ends the retries, those of cleanup steps too.
func (r *run) wait(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.stop.Done():
	case <-timer.C:
	}
	return r.stop.Err() == nil
}

// attempt runs the module once under the step timeout and returns the
// timeout context's error, to tell a timeout from other failures.
func (r *run) attempt(ctx context.Context, m module.Module, cfg any, v *vars.Vars, timeout time.Duration) (module.Result, error) {
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := &module.Env{
		Target: r.target.Name, Vars: v, HTTPClient: r.client, UserAgent: r.e.cfg.UserAgent,
		TLSConfig:    r.client.Transport.(*http.Transport).TLSClientConfig,
		TraceParent:  "00-" + r.traceID + "-" + randomHex(8) + "-01", // sampled: probe traffic is worth keeping
		AllowedHosts: r.target.AllowedHosts,
	}
	res := safeRun(sctx, m, cfg, env)
	return res, sctx.Err()
}

// yamlCut matches a value that yaml quoted in an error after cutting it to 7 bytes.
var yamlCut = regexp.MustCompile("(?s)`.{1,7}\\.\\.\\.`")

// maskYAMLCuts masks the beginning of a secret that such a quote ends with.
func maskYAMLCuts(v *vars.Vars, s string) string {
	return yamlCut.ReplaceAllStringFunc(s, func(q string) string {
		return "`" + v.RedactCut(q[1:len(q)-4]) + "...`"
	})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = crand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// safeRun keeps a panicking module from taking down every target.
func safeRun(ctx context.Context, m module.Module, cfg any, env *module.Env) (res module.Result) {
	defer func() {
		if p := recover(); p != nil {
			res = module.Result{Err: fmt.Errorf("module panicked: %v", p)}
		}
	}()
	return m.Run(ctx, cfg, env)
}

// newClient builds the HTTP client of one cycle: keep-alive and cookies live
// as long as the cycle, like a real client session.
func newClient(c config.TLS) (*http.Client, error) {
	return newClientWithCache(c, nil)
}

func newClientWithCache(c config.TLS, cache *tlsCache) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxResponseHeaderBytes = 1 << 20 // 1 MiB, down from Go's 10 MiB default
	baseDial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		policy, ok := module.RedirectPolicyFrom(ctx)
		if ok && policy.URL != nil && tr.Proxy != nil {
			// The operator chose the proxy, often on loopback; the policy is about the redirect's own host.
			p, err := tr.Proxy(&http.Request{URL: policy.URL})
			ok = p == nil || err != nil
		}
		if !ok {
			return baseDial(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if err := module.CheckRedirectAddr(ip, policy); err != nil {
				return nil, err
			}
			return baseDial(ctx, network, addr)
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no addresses resolved for %s", host)
		}
		for _, ip := range ips {
			if err := module.CheckRedirectAddr(ip, policy); err != nil {
				return nil, err
			}
		}
		var conn net.Conn
		for _, ip := range ips {
			if conn, err = baseDial(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	tr.TLSClientConfig = &tls.Config{
		MinVersion:         tlsMinVersion(c.MinVersion),
		InsecureSkipVerify: c.InsecureSkipVerify, //nolint:gosec // opt-in per target
	}
	if c.CAFile != "" {
		pool, err := cache.pool(c.CAFile)
		if err != nil {
			return nil, err
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	if c.CertFile != "" {
		cert, err := cache.cert(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, err
		}
		tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
	}
	jar, _ := cookiejar.New(nil) // never fails with nil options
	return &http.Client{Transport: tr, Jar: jar}, nil
}

func tlsMinVersion(v string) uint16 {
	if v == "1.3" {
		return tls.VersionTLS13
	}
	return tls.VersionTLS12
}
