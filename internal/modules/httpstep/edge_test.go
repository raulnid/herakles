package httpstep

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/module"
)

// A 307 or 308 asks for the same body again: it must not go to a host the server chose.
func TestBodyIsNotReplayedOnRedirect(t *testing.T) {
	other := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet || len(b) > 0 {
			t.Errorf("%s with body %q reached the other host", r.Method, b)
		}
	})
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		code := http.StatusFound
		_ = json.Unmarshal([]byte(r.URL.Query().Get("code")), &code)
		http.Redirect(w, r, other, code)
	})
	for code, want := range map[string]string{"302": "s ok: ", "307": "status 307, want 2xx", "308": "status 308, want 2xx"} {
		for _, body := range []string{`{json: {password: "{{ .vars.key }}"}}`, `{text: "{{ .vars.key }}"}`, `{multipart: {f: "{{ .vars.key }}"}}`, `{payload: {kind: random, size: 1KiB}}`} {
			if out := journey(t, "secret-pass", `{name: s, http: {method: POST, url: "`+origin+`/?code=`+code+`", body: `+body+`}}`); !strings.Contains(out, want) {
				t.Errorf("%s %s: %s", code, body, out)
			}
		}
	}
}

func TestEndlessResponsesAreBounded(t *testing.T) {
	zeros := make([]byte, 64<<10)
	plain := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		for {
			if _, err := w.Write(zeros); err != nil {
				return
			}
		}
	})
	bomb := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		for z := gzip.NewWriter(w); ; {
			if _, err := z.Write(zeros); err != nil {
				return
			}
		}
	})
	for name, url := range map[string]string{"endless": plain, "gzip bomb": bomb} {
		for assert, want := range map[string]string{"": "s ok: ", ", assert: {contains: x}": "too large", ", assert: {jsonpath: {$.a: 1}}": "too large"} {
			start := time.Now()
			out := journey(t, "unused", `{name: s, http: {url: "`+url+`"`+assert+`}}`)
			if took := time.Since(start); took > 3*time.Second || !strings.Contains(out, want) {
				t.Errorf("%s%s: after %s: %s", name, assert, took, out)
			}
		}
	}
}

func TestEarlyAnswerLeavesNoGoroutine(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	for range 5 {
		run(t, nil, config(t, "url: "+url+"\nmethod: POST\nbody: {multipart: {a: x, f: {payload: {kind: random, size: 50MiB}}}}"))
		run(t, nil, config(t, "url: "+url+"\nmethod: POST\nbody: {payload: {kind: zip, size: 50MiB}}"))
	}
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "writeParts") && !strings.Contains(stacks, "modules/payload.") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a body is still being produced after its step ended:\n%s", stacks)
		}
	}
}

// Compiled paths are shared by targets that run in parallel.
func TestSharedJSONPathIsSafeForConcurrentUse(t *testing.T) {
	doc := map[string]any{"a": []any{map[string]any{"n": json.Number("5"), "id": "x"}, map[string]any{"n": json.Number("50"), "id": "y"}}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if got, err := first(doc, "$.a[?(@.n > 10)].id"); err != nil || got != "y" {
					t.Errorf("got %v, %v", got, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// FuzzAllowedHosts looks for a URL that passes the allowlist but makes the
// client dial another host.
func FuzzAllowedHosts(f *testing.F) {
	for _, s := range []string{
		"http://api.example.test/", "https://API.example.test.:8443/x", "http://eu.cdn.example.test/", "http://[::1]/", "http://192.0.2.1/",
		"http://api.example.test@evil.test/", "http://evil.test#@api.example.test/", `http://evil.test\@api.example.test/`, "http://evil.test?.cdn.example.test/",
		"http://3221225985/", "http://0xc0000201/", "http://0300.0.2.1/", "http://192.0.2.1%25eth0/", "http://ap\u0130.example.test/", "http://evil.test%2f.cdn.example.test/",
		"http://api.example.test:80:81/", "http:api.example.test/", "http:///api.example.test/", "http://evil.test\u3002cdn.example.test/", "http://evil.test%00.cdn.example.test/",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, url string) {
		client := &http.Client{Transport: &http.Transport{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			h := strings.TrimSuffix(strings.ToLower(host), ".")
			if err != nil || (h != "api.example.test" && h != "192.0.2.1" && h != "::ffff:192.0.2.1" && !strings.HasSuffix(h, ".cdn.example.test")) {
				t.Errorf("%q passed the allowlist and dialed %q", url, addr)
			}
			return nil, io.ErrUnexpectedEOF
		}}}
		Module{}.Run(context.Background(), &Config{URL: url}, &module.Env{HTTPClient: client, AllowedHosts: []string{"api.example.test", "*.cdn.example.test", "192.0.2.1"}})
	})
}

// FuzzResponse feeds hostile bodies and digests to what reads them.
func FuzzResponse(f *testing.F) {
	f.Add([]byte(`{"a":[{"n":1e999,"b":null},{"n":-0.0}]}`), "sha-256=:AAAA:")
	f.Add([]byte("\xff\x00[[[[1]]]]"), "sha-256==")
	f.Add([]byte(`[18446744073709551616,1E+2]`), "SHA-256=x,sha-256=y")
	f.Fuzz(func(_ *testing.T, body []byte, digest string) {
		_, _ = parseDigest(digest)
		rb, err := readBody(bytes.NewReader(body), -1, true, true, true, 0)
		if err != nil {
			return
		}
		doc, err := rb.json()
		if err != nil {
			return
		}
		for _, path := range []string{"$..a", "$[?(@.n > 0)].b", "$.a[-1:].n", "$..[?(@.b == null)]"} {
			_, _ = first(doc, path)
		}
	})
}
