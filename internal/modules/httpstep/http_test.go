package httpstep

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/testpki"
	"github.com/raulnid/herakles/internal/vars"
)

func config(t *testing.T, src string) *Config {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	c := &Config{}
	if err := module.Decode(doc.Content[0], c); err != nil {
		t.Fatal(err)
	}
	return c
}

func run(t *testing.T, client *http.Client, c *Config) module.Result {
	t.Helper()
	if client == nil {
		client = &http.Client{}
	}
	return Module{}.Run(context.Background(), c, &module.Env{Target: "dev", Vars: vars.New(), HTTPClient: client, UserAgent: "herakles-test"})
}

func TestJSONRequestCaptureAndAssert(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("User-Agent") != "herakles-test" || r.Header.Get("X-Key") != "k" || in["api_key"] != "0123" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Session", "s-1")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"token":"tok","user":{"id":7,"roles":["a","b"]}}`)
	}))
	defer srv.Close()

	res := run(t, nil, config(t, `
method: post
url: `+srv.URL+`
headers: {X-Key: k}
body: {json: {api_key: "0123"}}
capture:
  token: {jsonpath: $.token, secret: true}
  session: {header: X-Session}
  code: {status: true}
  role: {jsonpath: "$.user.roles[1]"}
assert:
  jsonpath: {$.user.id: 7}
`))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := map[string]vars.Value{
		"token": {Raw: "tok", Secret: true}, "session": {Raw: "s-1"}, "code": {Raw: 201}, "role": {Raw: "b"},
	}
	for k, v := range want {
		if res.Captured[k] != v {
			t.Errorf("captured %s = %#v, want %#v", k, res.Captured[k], v)
		}
	}
	if res.Phases["total"] <= 0 || res.Phases["connect"] <= 0 {
		t.Errorf("phases not measured: %v", res.Phases)
	}
	if len(res.Transfers) != 0 {
		t.Errorf("a small JSON request is not a transfer: %+v", res.Transfers)
	}
}

func TestStatusAssertions(t *testing.T) {
	long := strings.Repeat("x", 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denied":
			http.Error(w, "no token", http.StatusUnauthorized)
		case "/patients/known":
			_, _ = io.WriteString(w, `[{"id": 1}]`)
		case "/patients/none":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message": "patient not found"}`)
		case "/patients/other":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message": "no such route"}`)
		case "/patients/route":
			http.NotFound(w, r)
		case "/broken":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "line1\nline2 "+long)
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	defer srv.Close()

	notFound := `assert: {status: [200, 404], on_status: {404: {jsonpath: {$.message: patient not found}}}}`
	cases := []struct{ name, cfg, wantErr string }{
		{"default accepts 2xx", "url: " + srv.URL + "/ok", ""},
		{"expected rejection", "url: " + srv.URL + "/denied\nassert: {status: [401, 403]}", ""},
		{"rejection did not happen", "url: " + srv.URL + "/ok\nassert: {status: [401, 403]}", "status 200, want [401 403]"},
		{"server error", "url: " + srv.URL + "/broken", "status 500, want 2xx; body: line1 line2 xxx"},
		{"on_status skipped for other codes", "url: " + srv.URL + "/patients/known\n" + notFound, ""},
		{"on_status met", "url: " + srv.URL + "/patients/none\n" + notFound, ""},
		{"on_status other message", "url: " + srv.URL + "/patients/other\n" + notFound, `assert jsonpath $.message = "no such route", want "patient not found"`},
		{"on_status not met", "url: " + srv.URL + "/patients/route\n" + notFound, "response is not JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := run(t, nil, config(t, tc.cfg)).Err
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), long[:excerptLen]) {
				t.Errorf("error carries more than %d bytes of body", excerptLen)
			}
		})
	}
}

func TestDownloadChecksum(t *testing.T) {
	payload := strings.Repeat("herakles", 64<<10) // 512 KiB
	sum := sha256.Sum256([]byte(payload))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))
	defer srv.Close()

	ok := config(t, "url: "+srv.URL+"\nassert: {sha256: "+strings.ToUpper(hex.EncodeToString(sum[:]))+", size: 524288}")
	if !(Module{}).IsTransfer(ok) {
		t.Error("a checksum assert makes the step a transfer")
	}
	res := run(t, nil, ok)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if len(res.Transfers) != 1 || res.Transfers[0].Direction != "download" || res.Transfers[0].Bytes != 524288 {
		t.Errorf("transfers = %+v", res.Transfers)
	}

	bad := run(t, nil, config(t, "url: "+srv.URL+"\nassert: {sha256: "+strings.Repeat("0", 64)+"}"))
	if bad.Err == nil || !strings.Contains(bad.Err.Error(), "body sha256 "+hex.EncodeToString(sum[:])) {
		t.Errorf("checksum mismatch: err = %v", bad.Err)
	}
	short := run(t, nil, config(t, "url: "+srv.URL+"\nassert: {size: 10}"))
	if short.Err == nil || !strings.Contains(short.Err.Error(), "body size 524288 bytes, want 10") {
		t.Errorf("size mismatch: err = %v", short.Err)
	}
}

func TestMultipart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, h, err := r.FormFile("doc")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		content, _ := io.ReadAll(f)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"name": r.FormValue("name"), "file": h.Filename, "type": h.Header.Get("Content-Type"), "content": string(content),
		})
	}))
	defer srv.Close()

	res := run(t, nil, config(t, `
method: POST
url: `+srv.URL+`
body:
  multipart:
    name: synthetic-1
    doc: {value: "hello", filename: notes.txt, content_type: text/plain}
assert:
  jsonpath: {$.name: synthetic-1, $.file: notes.txt, $.type: text/plain, $.content: hello}
`))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
}

func TestFailures(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	text := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"a":1}`)
	}))
	defer text.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res := Module{}.Run(ctx, config(t, "url: "+slow.URL), &module.Env{Vars: vars.New(), HTTPClient: &http.Client{}})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "deadline exceeded") {
		t.Errorf("timeout: err = %v", res.Err)
	}

	if err := run(t, nil, config(t, "url: "+down.URL)).Err; err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("endpoint down: err = %v", err)
	}
	if err := run(t, nil, config(t, "url: "+text.URL+"\ncapture: {x: {jsonpath: $.missing}}")).Err; err == nil || !strings.Contains(err.Error(), "matched nothing") {
		t.Errorf("missing jsonpath: err = %v", err)
	}
	if err := run(t, nil, config(t, "url: "+text.URL+"\nassert: {jsonpath: {$.a: 2}}")).Err; err == nil || !strings.Contains(err.Error(), "$.a = 1, want 2") {
		t.Errorf("jsonpath mismatch: err = %v", err)
	}
	if err := run(t, nil, config(t, "url: "+text.URL+"\ncapture: {x: {header: X-Nope}}")).Err; err == nil || !strings.Contains(err.Error(), "header X-Nope") {
		t.Errorf("missing header: err = %v", err)
	}
}

func TestNotJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html>gateway</html>")
	}))
	defer srv.Close()
	err := run(t, nil, config(t, "url: "+srv.URL+"\ncapture: {x: {jsonpath: $.a}}")).Err
	if err == nil || !strings.Contains(err.Error(), "not JSON") || !strings.Contains(err.Error(), "<html>gateway") {
		t.Errorf("err = %v", err)
	}
}

func TestTLSPhasesAndReuse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	client := srv.Client()

	first := run(t, client, config(t, "url: "+srv.URL))
	if first.Err != nil {
		t.Fatal(first.Err)
	}
	if first.Phases["tls"] <= 0 || first.Phases["wait"] <= 0 {
		t.Errorf("first request phases: %v", first.Phases)
	}
	second := run(t, client, config(t, "url: "+srv.URL))
	if second.Phases["tls"] != 0 || second.Phases["connect"] != 0 {
		t.Errorf("reused connection must report zero tls and connect: %v", second.Phases)
	}
}

func TestCertExpiry(t *testing.T) {
	ca := testpki.NewCA(t) // expires in 24h
	leaf := ca.Issue(t, 2, time.Now().Add(48*time.Hour).Truncate(time.Second))
	leaf.TLS.Certificate = append(leaf.TLS.Certificate, ca.Cert.Raw) // the CA expires first
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf.TLS}}
	srv.StartTLS()
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool}}}

	for i, name := range []string{"fresh", "reused"} {
		res := run(t, client, config(t, "url: "+srv.URL))
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		if i == 1 && res.Phases["tls"] != 0 {
			t.Fatalf("second request did not reuse the connection: %v", res.Phases)
		}
		if res.Cert == nil || !res.Cert.Equal(ca.Cert) {
			t.Errorf("%s connection: Cert = %v, want the CA, which expires first", name, res.Cert)
		}
	}

	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	if res := run(t, nil, config(t, "url: "+plain.URL)); res.Cert != nil {
		t.Errorf("plain HTTP: Cert = %v, want nil", res.Cert)
	}
}

func TestValidate(t *testing.T) {
	err := Module{}.Validate(config(t, `
body: {json: {}, text: x}
capture:
  both: {jsonpath: $.a, header: X}
  none: {secret: true}
  bad: {jsonpath: "$[?"}
assert: {status: [700], jsonpath: {"$..[": 1}, sha256: abc, on_status: {404: {jsonpath: {"$[": 1}}}}
`))
	for _, want := range []string{"on_status 404: not an accepted status", `on_status 404 jsonpath "$["`, "only one of json, text, multipart or payload", `assert sha256 "abc": want 64 hex`, `capture "both"`, `capture "none"`, `capture "bad": jsonpath`, "status 700", `assert jsonpath "$..["`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate error %v does not mention %q", err, want)
		}
	}
	if err := (Module{}).Validate(config(t, "url: http://x\ncapture: {a: {status: true}}")); err != nil {
		t.Errorf("valid config: %v", err)
	}
}

func TestOutputs(t *testing.T) {
	got := Module{}.Outputs(config(t, "capture: {a: {status: true}, b: {header: X}}"))
	if len(got) != 2 {
		t.Errorf("Outputs = %v", got)
	}
}

// store is a fake storage API: it hashes what it receives and serves it back.
func store(t *testing.T) *httptest.Server {
	var mu sync.Mutex
	var saved []byte
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write(saved)
			return
		case strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/"):
			f, h, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			saved, _ = io.ReadAll(f)
			w.Header().Set("X-Filename", h.Filename)
			w.Header().Set("X-Type", h.Header.Get("Content-Type"))
		default:
			saved, _ = io.ReadAll(r.Body)
			w.Header().Set("X-Type", r.Header.Get("Content-Type"))
		}
		sum := sha256.Sum256(saved)
		_ = json.NewEncoder(w).Encode(map[string]any{"sha256": hex.EncodeToString(sum[:]), "size": len(saved)})
	}))
}

func TestPayloadUploadAndVerify(t *testing.T) {
	srv := store(t)
	defer srv.Close()

	for name, body := range map[string]string{
		"multipart": "{multipart: {meta: synthetic, file: {payload: {kind: zip, size: 1MiB, as: upload}}}}",
		"raw":       "{payload: {kind: png, size: 64KiB, as: upload}}",
	} {
		t.Run(name, func(t *testing.T) {
			c := config(t, "method: POST\nurl: "+srv.URL+"\nbody: "+body+"\ncapture: {server_sum: {jsonpath: $.sha256}, ctype: {header: X-Type}}")
			if !(Module{}).IsTransfer(c) || len(Module{}.Outputs(c)) != 3 {
				t.Errorf("IsTransfer/Outputs wrong for a payload body: %v", Module{}.Outputs(c))
			}
			res := run(t, nil, c)
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			up, _ := res.Captured["upload"].Raw.(map[string]any)
			if up == nil || up["sha256"] != res.Captured["server_sum"].Raw {
				t.Fatalf("payload sha256 %v does not match what the server stored %v", up, res.Captured["server_sum"].Raw)
			}
			if want := map[string]string{"multipart": "application/zip", "raw": "image/png"}[name]; res.Captured["ctype"].Raw != want {
				t.Errorf("content type %v, want %s", res.Captured["ctype"].Raw, want)
			}
			if len(res.Transfers) != 1 || res.Transfers[0].Direction != "upload" || res.Transfers[0].Bytes < up["size"].(int64) {
				t.Errorf("transfers = %+v", res.Transfers)
			}

			// Download what was stored and verify it against the upload.
			down := run(t, nil, config(t, fmt.Sprintf("url: %s\nassert: {sha256: %s, size: %d}", srv.URL, up["sha256"], up["size"])))
			if down.Err != nil {
				t.Fatal(down.Err)
			}
		})
	}
}

func TestPayloadUploadNotReadByServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{}") // answers without reading the 8 MiB body
	}))
	defer srv.Close()
	res := run(t, nil, config(t, "method: PUT\nurl: "+srv.URL+"\nbody: {payload: {kind: random, size: 8MiB, as: up}}"))
	if res.Err == nil {
		t.Fatal("a payload the server did not receive must not be published as uploaded")
	}
}

func TestPayloadValidate(t *testing.T) {
	err := Module{}.Validate(config(t, "body: {multipart: {f: {value: x, payload: {kind: gif, size: 1}}}}"))
	for _, want := range []string{"value or payload, not both", `unknown payload kind "gif"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate error %v does not mention %q", err, want)
		}
	}
}

func TestSHA256FromResponseHeader(t *testing.T) {
	const content = "stored bytes"
	sum := sha256.Sum256([]byte(content))
	hexSum, b64Sum := hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(sum[:])
	wrong := sha256.Sum256([]byte("other"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Hex", hexSum)
		w.Header().Set("X-Amz-Checksum-Sha256", b64Sum)
		w.Header().Set("Content-Digest", "sha-512=:AAAA:, sha-256=:"+b64Sum+":")
		w.Header().Set("Digest", "SHA-256="+b64Sum)
		w.Header().Set("X-Wrong", hex.EncodeToString(wrong[:]))
		w.Header().Set("X-Garbage", "md5=abc")
		_, _ = io.WriteString(w, content)
	}))
	defer srv.Close()

	for _, h := range []string{"X-Hex", "X-Amz-Checksum-Sha256", "Content-Digest", "Digest"} {
		c := config(t, "url: "+srv.URL+"\nassert: {sha256_header: "+h+"}")
		if !(Module{}).IsTransfer(c) {
			t.Errorf("%s: a header checksum makes the step a transfer", h)
		}
		if err := run(t, nil, c).Err; err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	both := run(t, nil, config(t, "url: "+srv.URL+"\nassert: {sha256: "+hexSum+", sha256_header: Content-Digest}"))
	if both.Err != nil {
		t.Errorf("sha256 and sha256_header together: %v", both.Err)
	}
	for h, want := range map[string]string{
		"X-Wrong":   "but header X-Wrong says " + hex.EncodeToString(wrong[:]),
		"X-Garbage": "not a SHA-256 digest",
		"X-Missing": "header X-Missing not in response",
	} {
		err := run(t, nil, config(t, "url: "+srv.URL+"\nassert: {sha256_header: "+h+"}")).Err
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", h, err, want)
		}
	}
}

func TestTrailingDataIsNotJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"a":1} trailing`)
	}))
	defer srv.Close()
	err := run(t, nil, config(t, "url: "+srv.URL+"\ncapture: {a: {jsonpath: $.a}}")).Err
	if err == nil || !strings.Contains(err.Error(), "data after the first value") {
		t.Errorf("err = %v", err)
	}
}

func TestLargeIntegerCapturedExactly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":9007199254740993}`)
	}))
	defer srv.Close()
	res := run(t, nil, config(t, "url: "+srv.URL+"\ncapture: {id: {jsonpath: $.id}}"))
	if res.Err != nil || fmt.Sprint(res.Captured["id"].Raw) != "9007199254740993" {
		t.Errorf("id = %v, err %v", res.Captured["id"].Raw, res.Err)
	}
}

func TestRedirectToOtherHostDropsSecretHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.Header.Clone() }))
	defer other.Close()
	same := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/next", http.StatusFound)
			return
		}
		if r.URL.Path == "/next" {
			if r.Header.Get("X-Api-Key") == "" {
				http.Error(w, "same-host redirect lost the key", http.StatusBadRequest)
			}
			return
		}
		http.Redirect(w, r, other.URL+"/file", http.StatusFound)
	}))
	defer same.Close()

	v := vars.New()
	v.Set("key", vars.Value{Raw: "secret-key-123", Secret: true})
	env := &module.Env{Vars: v, HTTPClient: &http.Client{}}
	headers := "headers: {X-Api-Key: secret-key-123, X-Trace: plain}"

	if res := (Module{}).Run(context.Background(), config(t, "url: "+same.URL+"/start\n"+headers), env); res.Err != nil {
		t.Errorf("same-host redirect: %v", res.Err)
	}
	if res := (Module{}).Run(context.Background(), config(t, "url: "+same.URL+"/away\n"+headers), env); res.Err != nil {
		t.Fatal(res.Err)
	}
	h := <-got
	if h.Get("X-Api-Key") != "" || h.Get("X-Trace") != "plain" {
		t.Errorf("headers sent to the other host: %v", h)
	}
}

func TestHeaderAndPartInjectionRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	err := run(t, nil, config(t, "url: "+srv.URL+"\nheaders: {X-Id: \"1\\r\\nX-Injected: yes\"}")).Err
	if err == nil || !strings.Contains(err.Error(), "invalid header field value") {
		t.Errorf("CRLF in a header value: err = %v", err)
	}
	err = run(t, nil, config(t, "method: POST\nurl: "+srv.URL+"\nbody: {multipart: {f: {value: x, filename: a.txt, content_type: \"text/plain\\r\\nX-Injected: yes\"}}}")).Err
	if err == nil || !strings.Contains(err.Error(), "line break") {
		t.Errorf("CRLF in a part content type: err = %v", err)
	}
}

func TestTraceParentHeader(t *testing.T) {
	got := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.Header.Get("Traceparent") }))
	defer srv.Close()
	const tp = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	env := &module.Env{Vars: vars.New(), HTTPClient: &http.Client{}, TraceParent: tp}
	if res := (Module{}).Run(context.Background(), config(t, "url: "+srv.URL), env); res.Err != nil {
		t.Fatal(res.Err)
	}
	if h := <-got; h != tp {
		t.Errorf("traceparent = %q", h)
	}
	own := "00-11111111111111111111111111111111-2222222222222222-00"
	if res := (Module{}).Run(context.Background(), config(t, "url: "+srv.URL+"\nheaders: {traceparent: "+own+"}"), env); res.Err != nil {
		t.Fatal(res.Err)
	}
	if h := <-got; h != own {
		t.Errorf("a traceparent set in headers must win, got %q", h)
	}
}

func TestCaptureAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"id":"1","name":"synthetic-a"},{"id":"2","name":"prod-data"},{"id":"3","name":"synthetic-b"}]`)
	}))
	defer srv.Close()

	res := run(t, nil, config(t, `
url: `+srv.URL+`
capture:
  leftovers: {jsonpath: "$[?(@.name =~ /^synthetic-/)].id", all: true}
  none: {jsonpath: "$[?(@.name == 'x')].id", all: true}
`))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := res.Captured["leftovers"].Raw; !reflect.DeepEqual(got, []any{"1", "3"}) {
		t.Errorf("leftovers = %#v", got)
	}
	if got := res.Captured["none"].Raw; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("no match = %#v, want an empty list", got)
	}
	if err := (Module{}).Validate(config(t, "capture: {a: {header: X, all: true}}")); err == nil || !strings.Contains(err.Error(), "all needs jsonpath") {
		t.Errorf("Validate = %v", err)
	}
}

func TestRedirectDowngradeDropsSecretHeaders(t *testing.T) {
	v := vars.New()
	v.Set("key", vars.Value{Raw: "secret-key-123", Secret: true})
	c := withSafeRedirects(&module.Env{Vars: v, HTTPClient: &http.Client{}}, true)

	orig, _ := http.NewRequest(http.MethodGet, "https://api.example.com/start", nil)
	next, _ := http.NewRequest(http.MethodGet, "http://api.example.com/plain", nil)
	next.Header.Set("X-Api-Key", "secret-key-123")
	next.Header.Set("X-Trace", "plain")

	if err := c.CheckRedirect(next, []*http.Request{orig}); err != nil {
		t.Fatal(err)
	}
	if next.Header.Get("X-Api-Key") != "" || next.Header.Get("X-Trace") != "plain" {
		t.Errorf("headers after HTTPS->HTTP downgrade: %v", next.Header)
	}
}

func TestJSONPathCacheBounded(t *testing.T) {
	for i := range maxCachedPaths + 50 {
		if _, err := compile(fmt.Sprintf("$.items[%d]", i)); err != nil {
			t.Fatal(err)
		}
	}
	pathsMu.RLock()
	n := len(paths)
	pathsMu.RUnlock()
	if n > maxCachedPaths {
		t.Errorf("cached JSONPaths = %d, exceeds bound %d", n, maxCachedPaths)
	}
}

func TestRandomPayloadSendsContentLength(t *testing.T) {
	var gotCL int64
	var gotSum string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= 0 {
			http.Error(w, "Content-Length required", http.StatusLengthRequired)
			return
		}
		gotCL = r.ContentLength
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(data)
		gotSum = hex.EncodeToString(sum[:])
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res := run(t, nil, config(t, "method: PUT\nurl: "+srv.URL+"\nbody: {payload: {kind: random, size: 64KiB, as: upload}}"))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if gotCL != 64<<10 {
		t.Errorf("Content-Length = %d, want %d", gotCL, 64<<10)
	}
	up := res.Captured["upload"].Raw.(map[string]any)
	if up["sha256"] != gotSum || up["size"] != int64(64<<10) {
		t.Errorf("upload = %v, server sha256 = %s", up, gotSum)
	}
}

func TestRedirectStripsStandardAuthAndRefererAndBlocksSSRF(t *testing.T) {
	c := withSafeRedirects(&module.Env{Vars: vars.New(), HTTPClient: &http.Client{}}, true)

	// Cross-host redirect drops Authorization, Proxy-Authorization, Cookie, Referer even without tracked secrets.
	orig, _ := http.NewRequest(http.MethodGet, "https://api.example.com/start?token=raw", nil)
	next, _ := http.NewRequest(http.MethodGet, "https://sub.api.example.com/next", nil)
	for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer"} {
		next.Header.Set(h, "sensitive-value")
	}
	next.Header.Set("X-Public", "ok")
	if err := c.CheckRedirect(next, []*http.Request{orig}); err != nil {
		t.Fatalf("valid cross-host redirect failed: %v", err)
	}
	for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer"} {
		if got := next.Header.Get(h); got != "" {
			t.Errorf("%s leaked across hosts: %q", h, got)
		}
	}
	if next.Header.Get("X-Public") != "ok" {
		t.Errorf("non-sensitive header dropped: %v", next.Header)
	}

	// Multi-hop http -> https -> http downgrade strips headers even on same host.
	hop0, _ := http.NewRequest(http.MethodGet, "http://api.example.com/a", nil)
	hop1, _ := http.NewRequest(http.MethodGet, "https://api.example.com/b", nil)
	hop2, _ := http.NewRequest(http.MethodGet, "http://api.example.com/c", nil)
	hop2.Header.Set("Authorization", "Bearer tok")
	hop2.Header.Set("Cookie", "sid=1")
	if err := c.CheckRedirect(hop2, []*http.Request{hop0, hop1}); err != nil {
		t.Fatal(err)
	}
	if hop2.Header.Get("Authorization") != "" || hop2.Header.Get("Cookie") != "" {
		t.Errorf("multi-hop downgrade kept credentials: %v", hop2.Header)
	}

	// Dangerous redirect targets from a public origin are blocked.
	for _, bad := range []string{
		"file:///etc/passwd",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://127.0.0.1:9090/metrics",
		"http://localhost:9090/metrics",
		"http://sub.localhost:9090/metrics",
		"http://0.0.0.0:9090/metrics",
		"http://[::1]:9090/metrics",
	} {
		target, _ := http.NewRequest(http.MethodGet, bad, nil)
		if err := c.CheckRedirect(target, []*http.Request{orig}); err == nil {
			t.Errorf("redirect to %s should have been blocked", bad)
		}
	}
}

func TestMultipartFieldNameAndFilenameInjectionRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	for name, body := range map[string]string{
		"field name": `{"a\r\nX-Injected: yes": "v"}`,
		"filename":   `{f: {value: "v", filename: "a.txt\r\nX-Injected: yes"}}`,
		"nul":        `{f: {value: "v", filename: "a\u0000b.txt"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t, nil, config(t, "method: POST\nurl: "+srv.URL+"\nbody: {multipart: "+body+"}")).Err
			if err == nil || !strings.Contains(err.Error(), "line break or NUL") {
				t.Errorf("err = %v, want rejection", err)
			}
		})
	}
}

func TestJSONBodyReadIsBounded(t *testing.T) {
	var served int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat("a", 64<<10))
		for range 128 { // up to 8 MiB
			n, err := w.Write(chunk)
			served += int64(n)
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	res := run(t, nil, config(t, "url: "+srv.URL+"\ncapture: {a: {jsonpath: $.a}}"))
	if res.Err == nil || !strings.Contains(res.Err.Error(), "too large for jsonpath") {
		t.Fatalf("err = %v, want size limit error", res.Err)
	}
}

func TestBasicAuthDerivedSecretRedacted(t *testing.T) {
	const pass = "super-secret-pass"
	b64 := base64.StdEncoding.EncodeToString([]byte("alice:" + pass))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad auth: "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer srv.Close()

	v := vars.New()
	v.Set("pass", vars.Value{Raw: pass, Secret: true})
	env := &module.Env{Vars: v, HTTPClient: &http.Client{}}
	res := Module{}.Run(context.Background(), config(t, "url: "+srv.URL+"\nheaders: {Authorization: \"Basic "+b64+"\"}"), env)
	if res.Err == nil {
		t.Fatal("expected 401 failure")
	}
	if strings.Contains(res.Err.Error(), b64) {
		t.Errorf("Basic auth credential leaked: %v", res.Err)
	}
	if !strings.Contains(res.Err.Error(), "bad auth: Basic ***") {
		t.Errorf("unexpected error: %v", res.Err)
	}
}

func TestURLSchemeValidated(t *testing.T) {
	if err := (Module{}).Validate(config(t, "url: file:///etc/passwd")); err == nil || !strings.Contains(err.Error(), "want http or https") {
		t.Errorf("Validate accepted file:// URL: %v", err)
	}
	if res := run(t, nil, config(t, "url: gopher://example.com")); res.Err == nil || !strings.Contains(res.Err.Error(), "want http or https") {
		t.Errorf("Run accepted gopher:// URL: %v", res.Err)
	}
}

func TestAllowedHostsBlocksRequestAndRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "other")
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "http://evil.example.com/x", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer origin.Close()

	env := &module.Env{Vars: vars.New(), HTTPClient: &http.Client{}, AllowedHosts: []string{"127.0.0.1"}}
	if res := (Module{}).Run(context.Background(), config(t, "url: "+origin.URL+"/ok"), env); res.Err != nil {
		t.Fatalf("allowed host failed: %v", res.Err)
	}
	if res := (Module{}).Run(context.Background(), config(t, "url: "+origin.URL+"/redir"), env); res.Err == nil || !strings.Contains(res.Err.Error(), "allowed_hosts") {
		t.Errorf("disallowed redirect err = %v, want allowed_hosts error", res.Err)
	}
	restricted := &module.Env{Vars: vars.New(), HTTPClient: &http.Client{}, AllowedHosts: []string{"api.example.com"}}
	if res := (Module{}).Run(context.Background(), config(t, "url: "+origin.URL+"/ok"), restricted); res.Err == nil || !strings.Contains(res.Err.Error(), "allowed_hosts") {
		t.Errorf("disallowed host err = %v, want allowed_hosts error", res.Err)
	}
}

func TestFollowRedirectsFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusMovedPermanently)
			return
		}
		_, _ = io.WriteString(w, "final")
	}))
	defer srv.Close()

	res := run(t, nil, config(t, `
url: `+srv.URL+`/old
follow_redirects: false
capture:
  loc: {header: Location}
assert:
  status: [301]
  headers:
    Location: /new
`))
	if res.Err != nil {
		t.Fatalf("follow_redirects: false failed: %v", res.Err)
	}
	if res.Captured["loc"].Raw != "/new" {
		t.Errorf("captured Location = %v, want /new", res.Captured["loc"].Raw)
	}
}

func TestHeaderAndBodyTextAssertions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		w.Header().Add("Cache-Control", "no-store")
		w.Header().Add("Cache-Control", "private")
		if r.URL.Path == "/leak" {
			w.Header().Set("X-Powered-By", "php")
		}
		if r.URL.Path == "/unauth" {
			w.Header().Set("WWW-Authenticate", "Bearer realm=api")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "token expired: code=4012")
			return
		}
		_, _ = io.WriteString(w, "<html><body>status: READY version=2.4.1</body></html>")
	}))
	defer srv.Close()

	okCfg := `
url: ` + srv.URL + `/ok
assert:
  headers:
    X-Content-Type-Options: nosniff
    Strict-Transport-Security: {contains: "max-age=", matches: "includeSubDomains"}
    Cache-Control: {equals: private}
    Date: {present: true}
    X-Powered-By: {absent: true}
  contains: "status: READY"
  matches: "version=[0-9]+\\.[0-9]+\\.[0-9]+"
`
	if res := run(t, nil, config(t, okCfg)); res.Err != nil {
		t.Fatalf("valid header/body assertions failed: %v", res.Err)
	}

	onStatusCfg := `
url: ` + srv.URL + `/unauth
assert:
  status: [200, 401]
  on_status:
    401:
      headers: {WWW-Authenticate: {contains: "Bearer"}}
      contains: "token expired"
      matches: "code=[0-9]{4}"
`
	if res := run(t, nil, config(t, onStatusCfg)); res.Err != nil {
		t.Fatalf("on_status header/body assertions failed: %v", res.Err)
	}

	failCases := map[string]struct{ path, assert, want string }{
		"absent header present": {"/leak", `headers: {X-Powered-By: {absent: true}}`, `want absent`},
		"missing header":        {"/ok", `headers: {X-Missing: {present: true}}`, `not in response`},
		"equals mismatch":       {"/ok", `headers: {X-Content-Type-Options: sniff}`, `want "sniff"`},
		"contains mismatch":     {"/ok", `headers: {Strict-Transport-Security: {contains: "preload"}}`, `does not contain`},
		"matches mismatch":      {"/ok", `headers: {Strict-Transport-Security: {matches: "^foo"}}`, `does not match`},
		"body contains miss":    {"/ok", `contains: "NOT_HERE"`, `body does not contain`},
		"body matches miss":     {"/ok", `matches: "version=9\\."`, `body does not match`},
	}
	for name, tc := range failCases {
		t.Run(name, func(t *testing.T) {
			res := run(t, nil, config(t, "url: "+srv.URL+tc.path+"\nassert:\n  "+tc.assert))
			if res.Err == nil || !strings.Contains(res.Err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", res.Err, tc.want)
			}
		})
	}
}

func TestValidateHeaderAndBodyAssertions(t *testing.T) {
	err := Module{}.Validate(config(t, `
url: https://example.com
assert:
  matches: "[invalid"
  headers:
    Empty: {}
    Conflict: {absent: true, contains: x}
    BadRe: {matches: "(unclosed"}
  on_status:
    200:
      matches: "[bad"
`))
	for _, want := range []string{`assert matches "[invalid"`, `header "Empty"`, `absent cannot be combined`, `header "BadRe"`, `on_status 200 matches "[bad"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate err %v missing %q", err, want)
		}
	}
}
