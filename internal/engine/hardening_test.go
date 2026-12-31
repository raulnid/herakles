package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/module"
)

func TestForeachItemsAreBounded(t *testing.T) {
	items := make([]any, 5000)
	for i := range items {
		items[i] = fmt.Sprint(i)
	}
	e, rec := setup(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, foreach: ids, fake: {echo: "{{ .item }}"}}]}]
`)
	e.cfg.Vars = map[string]config.Var{"ids": {Value: items}}
	e.Once(context.Background())
	if n := len(ranSteps()); n != 1000 {
		t.Errorf("a list of %d items from a response ran %d requests, want 1000", len(items), n)
	}
	if s := rec.step("dev", "l", "s"); s.Status != Failed || !strings.Contains(s.Reason, "5000 items") {
		t.Errorf("a list that was cut must fail the step: %+v", s)
	}
}

func TestShutdownStopsCleanupRetries(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: dev}]
labors:
  - name: l
    steps: [{name: s, fake: {sleep: 5s}}]
    finally: [{name: clean, retry: {attempts: 20, delay: 100ms}, fake: {echo: clean, fail: down}}]
  - name: logout
    finalizer: true
    steps: [{name: bye, retry: {attempts: 20, delay: 100ms}, fake: {echo: bye, fail: down}}]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	e.Once(ctx)
	if took := time.Since(start); took > time.Second {
		t.Errorf("shutdown waited %s for retries", took)
	}
	if got := ranSteps(); fmt.Sprint(got) != "[clean bye]" {
		t.Errorf("ran %v, want each cleanup step once", got)
	}
	if s := rec.step("dev", "logout", "bye"); s.Status != Failed || s.Reason != "down" {
		t.Errorf("bye: %+v", s)
	}
}

func TestInterruptedRunIsNotASuccess(t *testing.T) {
	e, _ := setup(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, fake: {sleep: 5s}}, {name: never, fake: {}}]}]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if e.Once(ctx) {
		t.Error("Once = true for a run cancelled before its steps finished: -once exits 0")
	}
}

func TestCrossHostRedirectThroughLocalProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.URL.Host) }))
	defer proxy.Close()
	pu, _ := url.Parse(proxy.URL)
	def := http.DefaultTransport.(*http.Transport)
	old := def.Proxy
	def.Proxy = func(r *http.Request) (*url.URL, error) { // stands in for HTTP_PROXY, which Go reads once per process
		if r.URL.Host == "cdn.example.test" {
			return pu, nil
		}
		return nil, nil
	}
	defer func() { def.Proxy = old }()
	client, err := newClient(config.TLS{})
	if err != nil {
		t.Fatal(err)
	}
	redirectTo := func(target string) (*http.Response, error) { // the request httpstep makes after a redirect
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		return client.Do(req.WithContext(module.WithRedirectPolicy(context.Background(), module.RedirectPolicy{URL: req.URL})))
	}
	resp, err := redirectTo("http://cdn.example.test/x")
	if err != nil {
		t.Fatalf("redirect to another host through a proxy on loopback: %v", err)
	}
	resp.Body.Close()
	// The proxy's address is not a way around the policy.
	if resp, err := redirectTo(proxy.URL); err == nil {
		resp.Body.Close()
		t.Error("a redirect straight to the proxy's loopback address must stay blocked")
	}
}
