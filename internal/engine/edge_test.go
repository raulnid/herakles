package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/config"
	_ "github.com/raulnid/herakles/internal/modules/dnsstep"
	_ "github.com/raulnid/herakles/internal/modules/tcpstep"
	"github.com/raulnid/herakles/internal/testpki"
)

// validate parses and validates a config, returning whichever error comes first.
func validate(src string) error {
	cfg, err := config.Parse([]byte(src))
	if err != nil {
		return err
	}
	return Validate(cfg)
}

// oneStep is a config with a single step, given in flow style.
func oneStep(step string) string {
	return "targets: [{name: dev}]\nlabors: [{name: l, steps: [" + step + "]}]\n"
}

func TestAnchorsSharedBetweenSteps(t *testing.T) {
	src := `
vars: {token: {value: t0k3n}}
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - {name: a, http: {url: "http://h/a", headers: &auth {Authorization: "Bearer {{ .vars.token }}"}}}
      - {name: b, http: {url: "http://h/b", headers: *auth}}
      - {name: c, http: {url: "http://h/c", headers: {<<: *auth, X-Extra: "1"}}}
`
	if err := validate(src); err != nil {
		t.Errorf("an alias of an anchor in another step: %v", err)
	}
	e, _ := setup(t, `
vars: {v: {value: x}}
targets: [{name: dev}]
labors: [{name: l, steps: [{name: a, fake: &f {echo: "run {{ .vars.v }}"}}, {name: b, fake: *f}]}]
`)
	e.Once(context.Background())
	if got := ranSteps(); !slices.Equal(got, []string{"run x", "run x"}) {
		t.Errorf("ran %v", got)
	}
}

// A shutdown in the middle of the cycle is not a failure of the target, but it
// is not a pass either: -once must not exit 0 for steps that never ran.
func TestInterruptedCycleDoesNotPass(t *testing.T) {
	const src = `
targets: [{name: dev}]
labors:
  - name: first
    steps: [{name: slow, fake: {sleep: 10s}}, {name: never, fake: {echo: never}}]
  - name: second
    steps: [{name: also-never, fake: {echo: also-never}}]
  - name: bye
    finalizer: true
    steps: [{name: logout, fake: {echo: logout}}]
`
	for name, delay := range map[string]time.Duration{"before the first step": 0, "during a step": 20 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			e, rec := setup(t, src)
			ctx, cancel := context.WithTimeout(context.Background(), delay)
			defer cancel()
			if e.Once(ctx) {
				t.Error("Once = true, but no required step passed")
			}
			if got := ranSteps(); !slices.Equal(got, []string{"logout"}) {
				t.Errorf("ran %v, want only the finalizer", got)
			}
			if c := rec.cycles[0]; c.OK || !c.Interrupted || c.Err != nil {
				t.Errorf("cycle = %+v, want interrupted, neither passed nor failed", c)
			}
		})
	}
}

func TestInterruptedCycleKeepsAnEarlierFailure(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, fake: {fail: down}}], finally: [{name: c, fake: {sleep: 30ms}}]}, {name: next, steps: [{name: x, fake: {}}]}]
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if e.Once(ctx) {
		t.Error("Once = true")
	}
	if c := rec.cycles[0]; c.OK || c.Interrupted {
		t.Errorf("cycle = %+v, want failed: the step failed before the shutdown", c)
	}
}

// "Retries stop immediately on shutdown", cleanup included: a cleanup that
// keeps failing would eat the grace period of every finalizer after it.
func TestCleanupRetriesStopOnShutdown(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: dev}]
labors:
  - name: l
    steps: [{name: s, fake: {sleep: 10s}}]
    finally: [{name: cleanup, retry: {attempts: 3, delay: 3s}, fake: {echo: cleanup, fail: "still busy"}}]
  - name: bye
    finalizer: true
    steps: [{name: logout, retry: {attempts: 3, delay: 3s}, fake: {echo: logout, fail: "still busy"}}]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	e.Once(ctx)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("shutdown waited %s for retries", took)
	}
	if got := ranSteps(); !slices.Equal(got, []string{"cleanup", "logout"}) {
		t.Errorf("ran %v, want each cleanup tried exactly once", got)
	}
	if s := rec.step("dev", "l", "cleanup"); s.Status != Failed || s.Reason != "still busy" {
		t.Errorf("cleanup = %v %q, want the real failure", s.Status, s.Reason)
	}
}

func TestCleanupRetryDelayInterruptedByShutdown(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, fake: {}}], finally: [{name: c, retry: {attempts: 2, delay: 5s}, fake: {echo: c, fail: busy}}]}]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond) // lands in the delay
	defer cancel()
	start := time.Now()
	e.Once(ctx)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s", took)
	}
	if s := rec.step("dev", "l", "c"); s.Status != Failed || !strings.HasSuffix(s.Reason, "busy") {
		t.Errorf("c = %v %q", s.Status, s.Reason)
	}
}

func TestCleanupStillRetriesWithoutShutdown(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, fake: {}}], finally: [{name: c, retry: {attempts: 4, delay: 1ms}, fake: {echo: c, fail_until: 3}}]}]
`)
	if !e.Once(context.Background()) {
		t.Errorf("Once = false: %+v", rec.steps)
	}
	if got := ranSteps(); len(got) != 3 {
		t.Errorf("cleanup ran %d times, want 3", len(got))
	}
}

// On a safe target the steps that need the output of a mutating step are
// skipped. They used to run with whatever the variable held before it.
func TestSafeTargetDoesNotReuseAnOlderValue(t *testing.T) {
	for name, src := range map[string]string{
		"captured earlier": `
targets: [{name: prod, safe: true}]
labors:
  - name: l
    steps:
      - {name: find, fake: {set: {id: customer-project}}}
      - {name: create, mutating: true, fake: {set: {id: synthetic-project}}}
      - {name: use, fake: {echo: "use {{ .vars.id }}"}}
      - {name: unrelated, fake: {echo: unrelated}}
    finally: [{name: note, fake: {echo: "note {{ .vars.id }}"}}]
`,
		"declared default": `
vars: {id: {value: customer-project}}
targets: [{name: prod, safe: true}]
labors:
  - name: l
    steps:
      - {name: create, mutating: true, fake: {set: {id: synthetic-project}}}
      - {name: use, fake: {echo: "use {{ .vars.id }}"}}
      - {name: unrelated, fake: {echo: unrelated}}
    finally: [{name: note, fake: {echo: "note {{ .vars.id }}"}}]
`,
		"foreach list": `
vars: {id: {value: customer-project}, ids: {value: [customer-project]}}
targets: [{name: prod, safe: true}]
labors:
  - name: l
    steps:
      - {name: create, mutating: true, fake: {set: {ids: synthetic-project}}}
      - {name: use, foreach: ids, fake: {echo: "use {{ .item }}"}}
      - {name: unrelated, fake: {echo: unrelated}}
    finally: [{name: note, fake: {echo: "note {{ .vars.id }}"}}]
`,
	} {
		t.Run(name, func(t *testing.T) {
			e, rec := setup(t, src)
			if !e.Once(context.Background()) {
				t.Errorf("Once = false: %+v", rec.steps)
			}
			// Cleanup keeps the last value known: it must not be lost.
			if got := ranSteps(); !slices.Equal(got, []string{"unrelated", "note customer-project"}) {
				t.Errorf("ran %v", got)
			}
			if s := rec.step("prod", "l", "use"); s.Status != Skipped || !strings.Contains(s.Reason, "which was not set") {
				t.Errorf("use = %v %q, want skipped", s.Status, s.Reason)
			}
		})
	}
}

func TestSkippedOutputComesBackWhenSetAgain(t *testing.T) {
	e, rec := setup(t, `
targets: [{name: prod, safe: true}]
labors:
  - name: l
    steps:
      - {name: create, mutating: true, fake: {set: {id: new}}}
      - {name: find, fake: {set: {id: found}}}
      - {name: use, fake: {echo: "use {{ .vars.id }}"}}
`)
	e.Once(context.Background())
	if got := ranSteps(); !slices.Equal(got, []string{"use found"}) {
		t.Errorf("ran %v: %+v", got, rec.steps)
	}
}

// An id captured from JSON is a number as often as a string, and the docs tell
// everyone to write it as {{ .vars.id | pathescape }}, cleanup included.
func TestNumericIDsInPathEscape(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `[{"id":41,"name":"synthetic-old"},{"id":7,"name":"customer"}]`)
		case http.MethodPost:
			fmt.Fprint(w, `{"id":9007199254740993}`)
		case http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
		}
	}))
	defer srv.Close()
	e, rec := setup(t, `
vars: {base: {value: "`+srv.URL+`"}}
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - {name: list, http: {url: "{{ .vars.base }}", capture: {old: {jsonpath: "$[?(@.name =~ /^synthetic-/)].id", all: true}}}}
      - {name: sweep, optional: true, foreach: old, http: {method: DELETE, url: "{{ .vars.base }}/p/{{ .item | pathescape }}"}}
      - {name: create, http: {method: POST, url: "{{ .vars.base }}", capture: {id: {jsonpath: $.id}}}}
      - {name: broken, fake: {fail: down}}
    finally:
      - {name: cleanup, optional: true, http: {method: DELETE, url: "{{ .vars.base }}/p/{{ .vars.id | pathescape }}"}}
`)
	e.Once(context.Background())
	if want := []string{"/p/41", "/p/9007199254740993"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %v, want %v\nsweep: %s\ncleanup: %s", deleted, want, rec.step("dev", "l", "sweep").Reason, rec.step("dev", "l", "cleanup").Reason)
	}
}

func TestNeedsNamesTheForeachList(t *testing.T) {
	e, rec := setup(t, `
vars: {ids: {value: [a]}, base: {value: x}}
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, foreach: ids, fake: {echo: "{{ .vars.base }}{{ .item }}"}}]}]
`)
	e.Once(context.Background())
	if got := rec.step("dev", "l", "s").Needs; !slices.Equal(got, []string{"base", "ids"}) {
		t.Errorf("needs = %v, want the variables the step reads, its list included", got)
	}
}

func TestValidateFinallyOutputsReachLaterLabors(t *testing.T) {
	src := `
targets: [{name: dev}]
labors:
  - {name: a, steps: [{name: s, fake: {}}], finally: [{name: f, fake: {set: {left: "3"}}}]}
  - {name: b, steps: [{name: use, fake: {echo: "left {{ .vars.left }}"}}]}
`
	e, _ := setup(t, src)
	if !e.Once(context.Background()) {
		t.Fatal("the config must run")
	}
	if got := ranSteps(); !slices.Equal(got, []string{"left 3"}) {
		t.Errorf("ran %v", got)
	}
	if err := validate(src); err != nil {
		t.Errorf("validate rejects a config that runs: %v", err)
	}
}

// Two payloads or captures writing one variable: which one wins was random.
func TestValidateRejectsAnOutputSetTwice(t *testing.T) {
	for name, http := range map[string]string{
		"two payloads":        `{url: "http://h", body: {multipart: {a: {payload: {kind: zip, size: 1, as: up}}, b: {payload: {kind: png, size: 1, as: up}}}}}`,
		"capture and payload": `{url: "http://h", body: {payload: {kind: zip, size: 1, as: up}}, capture: {up: {status: true}}}`,
	} {
		if err := validate(oneStep("{name: s, http: " + http + "}")); err == nil || !strings.Contains(err.Error(), `output "up": set more than once`) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// "Delete what the labor created, even if a step in between failed", also when
// that step is the one that created it: the server said 201 and the id, but
// something else in the answer was wrong.
func TestCleanupAfterACreateThatFailedItsChecks(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
		case r.URL.Path == "/taken":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"id":"customer"}`)
		default:
			w.Header().Set("X-Session", "sess-secret-1")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"new","state":"broken"}`)
		}
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		create string
		want   []string
	}{
		"wrong body":      {`url: "` + srv.URL + `", assert: {jsonpath: {$.state: ready}}, capture: {id: {jsonpath: $.id}}`, []string{"/p/new"}},
		"another capture": {`url: "` + srv.URL + `", capture: {id: {jsonpath: $.id}, etag: {header: ETag}}`, []string{"/p/new"}},
		// Maybe not created by the probe: never touch it.
		"not the status of a create": {`url: "` + srv.URL + `", assert: {status: [202]}, capture: {id: {jsonpath: $.id}}`, nil},
		"conflict":                   {`url: "` + srv.URL + `/taken", capture: {id: {jsonpath: $.id}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			deleted = nil
			e, rec := setup(t, `
vars: {old: {value: x}}
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - {name: create, mutating: true, optional: true, http: {method: POST, `+tc.create+`}}
      - {name: use, fake: {echo: "use {{ .vars.id }}"}}
    finally:
      - {name: cleanup, http: {method: DELETE, url: "`+srv.URL+`/p/{{ .vars.id | pathescape }}"}}
`)
			if e.Once(context.Background()) {
				t.Error("Once = true")
			}
			if !slices.Equal(deleted, tc.want) {
				t.Errorf("deleted %v, want %v; cleanup: %v %s", deleted, tc.want, rec.step("dev", "l", "cleanup").Status, rec.step("dev", "l", "cleanup").Reason)
			}
			// The step failed: what it captured is no input for the next steps.
			if s := rec.step("dev", "l", "use"); s.Status != Failed || !strings.Contains(s.Reason, `undefined variable "id"`) {
				t.Errorf("use = %v %q", s.Status, s.Reason)
			}
		})
	}
}

func TestSecretOfAFailedCreateIsMaskedInCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "bad session "+r.Header.Get("X-Session"))
			return
		}
		fmt.Fprint(w, `{"session":"sess-secret-1"}`)
	}))
	defer srv.Close()
	e, rec := setup(t, `
targets: [{name: dev}]
labors:
  - name: l
    steps: [{name: open, mutating: true, http: {method: POST, url: "`+srv.URL+`", assert: {jsonpath: {$.state: ready}}, capture: {sid: {jsonpath: $.session, secret: true}}}}]
    finally: [{name: close, http: {method: DELETE, url: "`+srv.URL+`", headers: {X-Session: "{{ .vars.sid }}"}}}]
`)
	e.Once(context.Background())
	if s := rec.step("dev", "l", "close"); s.Status != Failed || !strings.HasSuffix(s.Reason, "bad session ***") {
		t.Errorf("close = %v %q", s.Status, s.Reason)
	}
}

// The assert of a lookup may be what keeps cleanup away from real data.
func TestFailedGuardKeepsCleanupAway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Error("deleted a project the guard refused")
		}
		fmt.Fprint(w, `{"id":"customer","name":"production"}`)
	}))
	defer srv.Close()
	e, rec := setup(t, `
targets: [{name: dev}]
labors:
  - name: l
    steps: [{name: find, http: {url: "`+srv.URL+`", assert: {jsonpath: {$.name: synthetic}}, capture: {id: {jsonpath: $.id}}}}]
    finally: [{name: cleanup, http: {method: DELETE, url: "`+srv.URL+`/{{ .vars.id }}"}}]
`)
	e.Once(context.Background())
	if s := rec.step("dev", "l", "cleanup"); s.Status != Skipped {
		t.Errorf("cleanup = %v %q", s.Status, s.Reason)
	}
}

func TestForeachRetryTimeoutAndCaptureTogether(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		n := hits[r.URL.Path]
		mu.Unlock()
		switch {
		case r.URL.Path == "/b" && n < 3: // comes back at the third attempt
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/slow":
			<-r.Context().Done()
		}
		fmt.Fprintf(w, `{"last":"%s-%d"}`, r.URL.Path, n)
	}))
	defer srv.Close()
	e, rec := setup(t, `
vars: {good: {value: [a, b, c]}, bad: {value: [a, slow, c]}}
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - {name: poll, foreach: good, retry: {attempts: 3, delay: 1ms}, http: {url: "`+srv.URL+`/{{ .item }}", capture: {last: {jsonpath: $.last}}}}
      - {name: use, fake: {echo: "{{ .vars.last }}"}}
      - {name: slow, foreach: bad, timeout: 40ms, retry: {attempts: 2, delay: 1ms}, optional: true, http: {url: "`+srv.URL+`/{{ .item }}", capture: {last: {jsonpath: $.last}}}}
`)
	if !e.Once(context.Background()) {
		t.Errorf("Once = false: %+v", rec.steps)
	}
	if got := ranSteps(); !slices.Equal(got, []string{"/c-1"}) {
		t.Errorf("last = %v, want the capture of the last item", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := map[string]int{"/a": 2, "/b": 3, "/c": 1, "/slow": 2}; !maps.Equal(hits, want) {
		t.Errorf("requests = %v, want %v: each item has its own attempts, the first failing one ends the step", hits, want)
	}
	if s := rec.step("dev", "l", "poll"); !slices.Equal(s.Captured, []string{"last"}) {
		t.Errorf("captured = %v, want the name once", s.Captured)
	}
	if s := rec.step("dev", "l", "slow"); s.Status != Failed || !strings.HasPrefix(s.Reason, "item 2 of 3: after 2 attempts: timeout after 40ms: ") {
		t.Errorf("slow = %v %q", s.Status, s.Reason)
	}
	if rec.starts != 3 || len(rec.steps) != 3 {
		t.Errorf("%d starts and %d ends for 3 steps", rec.starts, len(rec.steps))
	}
}

// The example of the docs: resolve, then check the TLS of every address.
func TestResolveThenCheckEveryAddress(t *testing.T) {
	ca := testpki.NewCA(t)
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Issue(t, 2, time.Now().Add(time.Hour)).TLS}}
	srv.StartTLS()
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, ca.PEM, 0o600); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	e, rec := setup(t, `
targets: [{name: dev, allowed_hosts: [localhost, 127.0.0.1], tls: {ca_file: "`+caFile+`"}}]
labors:
  - name: l
    steps:
      - {name: resolve, dns: {name: localhost, capture: {ips: {all: true}}, assert: {equals: 127.0.0.1}}}
      - {name: tls, foreach: ips, tcp: {addr: "{{ .item }}:`+port+`", tls: true, server_name: localhost}}
      - {name: wrong-name, optional: true, foreach: ips, tcp: {addr: "{{ .item }}:`+port+`", tls: true, server_name: other.example}}
`)
	if !e.Once(context.Background()) {
		t.Errorf("Once = false: %+v", rec.steps)
	}
	if s := rec.step("dev", "l", "tls"); s.Status != OK || s.Cert == nil || s.Phases["tls"] <= 0 {
		t.Errorf("tls = %+v", s)
	}
	if s := rec.step("dev", "l", "wrong-name"); s.Status != Failed || !strings.Contains(s.Reason, "other.example") {
		t.Errorf("wrong-name = %v %q", s.Status, s.Reason)
	}
}

// One connection per cycle, and nothing left after it, even when steps time
// out in the middle of an upload.
func TestCyclesDoNotLeak(t *testing.T) {
	var opened, closed atomic.Int32
	stalled := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stall" {
			_, _ = io.CopyN(io.Discard, r.Body, 1000)
			<-stalled
		}
		fmt.Fprint(w, "ok")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	e, rec := setup(t, `
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - {name: a, http: {url: "`+srv.URL+`"}}
      - {name: b, http: {url: "`+srv.URL+`"}}
      - {name: stall, optional: true, timeout: 20ms, http: {method: PUT, url: "`+srv.URL+`/stall", body: {multipart: {f: {payload: {kind: png, size: 50MiB, as: up}}}}}}
`)
	before := runtime.NumGoroutine()
	const cycles = 5
	for range cycles {
		if !e.Once(context.Background()) {
			t.Fatalf("Once = false: %+v", rec.steps)
		}
	}
	close(stalled)
	for name, ok := range map[string]func() bool{
		"every connection to close": func() bool { return closed.Load() == opened.Load() },
		"the goroutines to end":     func() bool { return runtime.NumGoroutine() <= before },
	} {
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("still waiting for %s: %d of %d connections closed, %d goroutines, %d before", name, closed.Load(), opened.Load(), runtime.NumGoroutine(), before)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if n := opened.Load(); n > 2*cycles {
		t.Errorf("%d connections in %d cycles: the steps of a cycle do not share them", n, cycles)
	}
}

func TestRunKeepsTheInterval(t *testing.T) {
	e, rec := setup(t, `
interval: 40ms
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, fake: {echo: x}}]}]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	e.Run(ctx)
	if n := len(rec.cycles); n < 2 || n > 4 {
		t.Errorf("%d cycles in 150ms at an interval of 40ms", n)
	}
}

// Validate must not panic, and what it accepts must run without one.
func FuzzValidateAndRun(f *testing.F) {
	for _, s := range []string{
		`fake: {echo: "{{ .vars.v }}", set: {a: b}}`,
		`foreach: l, retry: {attempts: 2, delay: 0s}, fake: {echo: "{{ .item }}", fail: x}`,
		`mutating: true, optional: true, timeout: 1ms, fake: {sleep: 5ms}`,
		`fake: {echo: "{{ index .vars \"v\" }}{{ .cycle.id | upper }}"}`,
		`tcp: {addr: "{{ .vars.v }}"}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, step string) {
		cfg, err := config.Parse([]byte("vars: {v: {value: x}, l: {value: [1, 2]}}\ntargets: [{name: a}, {name: b, safe: true}]\nlabors: [{name: l, steps: [{name: s, " + step + "}], finally: [{name: f, " + step + "}]}]\n"))
		if err != nil || Validate(cfg) != nil {
			return
		}
		for _, l := range cfg.Labors { // the network, long sleeps and deliberate panics are not the point
			for _, s := range append(slices.Clone(l.Steps), l.Finally...) {
				if s.Module != "fake" || s.Retry != nil && s.Retry.Attempts > 3 {
					return
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		New(cfg, nil).Once(ctx)
		ranSteps()
	})
}
