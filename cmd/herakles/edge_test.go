package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Re-executed with this set, the test binary is herakles itself.
const asMain = "HERAKLES_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(asMain) != "" {
		main()
	}
	os.Exit(m.Run())
}

func configFile(t *testing.T, src string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "herakles.yaml")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// output is a stderr that can be read while run writes to it.
type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// "run -once true -target dev" stops parsing at "true": -target was dropped
// without a word and every target was probed.
func TestLeftoverArguments(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	cfg := configFile(t, `
targets: [{name: dev}, {name: prod}]
labors: [{name: l, steps: [{name: s, http: {url: "`+srv.URL+`"}}]}]
`)
	for _, args := range [][]string{
		{"run", "-config", cfg, "-once", "true", "-target", "dev"},
		{"run", "-config", cfg, "-once", "extra"},
		{"validate", "-config", cfg, "other.yaml"},
	} {
		var out output
		if got := run(args, &out); got != 2 || !strings.Contains(out.String(), "unexpected argument") {
			t.Errorf("%v: exit %d, output %q, want a usage error", args[2:], got, out.String())
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d requests sent", n)
	}
}

func TestOnceExitCodeAndReport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	cfg := configFile(t, `
targets: [{name: good, vars: {path: {value: /ok}}}, {name: bad, vars: {path: {value: /bad}}}]
labors:
  - name: l
    steps:
      - {name: check, http: {url: "`+srv.URL+`{{ .vars.path }}"}}
      - {name: after, http: {url: "`+srv.URL+`/ok"}}
`)
	report := filepath.Join(t.TempDir(), "report.xml")
	for _, tc := range []struct {
		args     []string
		want     int
		inReport []string
	}{
		{[]string{"-target", "good"}, 0, []string{`tests="2" failures="0"`, "good/l"}},
		{[]string{"-target", "bad"}, 1, []string{`tests="1" failures="1"`, "status 500"}},
		{nil, 1, []string{`tests="3" failures="1"`, "good/l", "bad/l"}},
	} {
		var out output
		args := append([]string{"run", "-config", cfg, "-once", "-report", report, "-log-level", "error"}, tc.args...)
		if got := run(args, &out); got != tc.want {
			t.Errorf("%v: exit %d, want %d\n%s", tc.args, got, tc.want, out.String())
		}
		b, err := os.ReadFile(report)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.inReport {
			if !strings.Contains(string(b), want) {
				t.Errorf("%v: report misses %q:\n%s", tc.args, want, b)
			}
		}
	}
	var out output
	if got := run([]string{"run", "-config", cfg, "-once", "-target", "good", "-report", filepath.Join(t.TempDir(), "no", "dir.xml")}, &out); got != 1 || !strings.Contains(out.String(), "cannot write the report") {
		t.Errorf("unwritable report: exit %d\n%s", got, out.String())
	}
}

// freeAddr is a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The whole life of the service: serve, probe, SIGTERM in the middle of a
// step, cleanup, exit 0.
func TestServeUntilSIGTERM(t *testing.T) {
	started, loggedOut := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			once.Do(func() { close(started) })
			<-r.Context().Done()
		case "/logout":
			close(loggedOut)
		}
	}))
	defer srv.Close()
	listen := freeAddr(t)
	cfg := configFile(t, `
listen: "`+listen+`"
targets: [{name: dev, tls: {insecure_skip_verify: true}}]
labors:
  - name: l
    steps: [{name: slow, http: {url: "`+srv.URL+`/slow"}}]
  - name: bye
    finalizer: true
    steps: [{name: logout, http: {url: "`+srv.URL+`/logout"}}]
`)
	var out output
	exit := make(chan int, 1)
	go func() { exit <- run([]string{"run", "-config", cfg}, &out) }()
	<-started

	get := func(method, path string) (int, http.Header, string) {
		req, _ := http.NewRequest(method, "http://"+listen+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
	waitFor(t, "/health", func() bool { code, _, _ := get("GET", "/health"); return code == 200 })
	if _, h, body := get("GET", "/health"); body != "ok\n" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("/health = %q %v", body, h)
	}
	if code, _, body := get("GET", "/metrics"); code != 200 || !strings.Contains(body, "herakles_build_info{") {
		t.Errorf("/metrics = %d %.200s", code, body)
	}
	if code, _, _ := get("POST", "/metrics"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = %d", code)
	}
	if code, _, _ := get("GET", "/"); code != http.StatusNotFound {
		t.Errorf("/ = %d", code)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit %d after SIGTERM\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("still running after SIGTERM\n%s", out.String())
	}
	select {
	case <-loggedOut:
	default:
		t.Error("the finalizer did not run")
	}
	for _, want := range []string{"herakles started: 1 targets, 2 labors", "certificate verification is disabled", "-- skipped: shutting down", "herakles stopped"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log misses %q:\n%s", want, out.String())
		}
	}
	if code, _, _ := get("GET", "/health"); code != 0 {
		t.Error("the metrics server outlived run")
	}
}

func TestPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := configFile(t, `
listen: "`+ln.Addr().String()+`"
targets: [{name: dev}]
labors: [{name: l, steps: [{name: s, tcp: {addr: "`+ln.Addr().String()+`"}}]}]
`)
	var out output
	exit := make(chan int, 1)
	go func() { exit <- run([]string{"run", "-config", cfg}, &out) }()
	select {
	case code := <-exit:
		if code != 1 || !strings.Contains(out.String(), "metrics server: listen tcp") {
			t.Errorf("exit %d\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runs on without metrics")
	}
}

func TestMainProcess(t *testing.T) {
	for args, want := range map[string]struct {
		code int
		out  string
	}{
		"version": {0, "herakles dev go"},
		"":        {2, "usage:"},
		"validate -config ../../internal/config/testdata/invalid.yaml": {1, "invalid.yaml: "},
	} {
		cmd := exec.Command(os.Args[0], strings.Fields(args)...)
		cmd.Env = append(os.Environ(), asMain+"=1")
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != want.code || !strings.Contains(string(out), want.out) {
			t.Errorf("herakles %s: exit %d, want %d\n%s", args, code, want.code, out)
		}
	}
}

func TestValidateReportsEveryMistake(t *testing.T) {
	cfg := configFile(t, `
targets: [{name: dev}]
labors: [{name: l, steps: [{name: a, http: {}}, {name: b, tcp: {addr: nope}}, {name: c, http: {url: "{{ .vars.ghost }}"}}]}]
`)
	var out output
	if got := run([]string{"validate", "-config", cfg}, &out); got != 1 {
		t.Errorf("exit %d", got)
	}
	for _, want := range []string{"url is required", "missing port", `variable "ghost"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output misses %q:\n%s", want, out.String())
		}
	}
}
