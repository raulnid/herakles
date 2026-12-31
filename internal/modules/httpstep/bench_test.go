package httpstep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/vars"
)

func benchConfig(b *testing.B, src string) *Config {
	b.Helper()
	c := &Config{}
	if err := yaml.Unmarshal([]byte(src), c); err != nil {
		b.Fatal(err)
	}
	if err := (Module{}).Validate(c); err != nil {
		b.Fatal(err)
	}
	return c
}

// projectList is the JSON a list endpoint answers with n projects.
func projectList(n int) []byte {
	type project struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"`
	}
	out := make([]project, n)
	for i := range out {
		out[i] = project{ID: fmt.Sprintf("%016x", i), Name: fmt.Sprintf("customer-%d", i), Size: 5 << 20, SHA256: strings.Repeat("ab", 32)}
	}
	b, _ := json.Marshal(out)
	return b
}

// BenchmarkRun is one request on a kept-alive loopback connection, server
// included.
func BenchmarkRun(b *testing.B) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 5<<20/16)
	sum := sha256.Sum256(file)
	list := projectList(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/me":
			_, _ = io.WriteString(w, `{"user":"synthetic"}`)
		case "/list":
			_, _ = w.Write(list)
		case "/file":
			_, _ = w.Write(file)
		case "/upload":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"0123456789abcdef"}`)
		}
	}))
	defer srv.Close()
	v := vars.New()
	v.Set("token", vars.Value{Raw: "0123456789abcdef0123456789abcdef", Secret: true})
	env := &module.Env{Vars: v, HTTPClient: srv.Client(), UserAgent: "herakles/bench"}
	for _, bc := range []struct {
		name, src string
		bytes     int64
	}{
		{"json", `
url: %s/me
headers: {Authorization: "Bearer 0123456789abcdef0123456789abcdef"}
assert: {jsonpath: {$.user: synthetic}}`, 0},
		{"list100", `
url: %s/list
capture: {leftovers: {jsonpath: "$[?(@.name =~ /^synthetic-/)].id", all: true}}`, 0},
		{"download5MiB", `
url: %s/file
assert: {size: 5242880}`, 5 << 20},
		{"downloadHash5MiB", fmt.Sprintf(`
url: %%s/file
assert: {size: 5242880, sha256: %s}`, hex.EncodeToString(sum[:])), 5 << 20},
		{"uploadZip5MiB", `
method: POST
url: %s/upload
body: {multipart: {name: synthetic-0badc0de, file: {payload: {kind: zip, size: 5MiB, as: upload}}}}
assert: {status: [201]}
capture: {project_id: {jsonpath: $.id}}`, 5 << 20},
		{"uploadRandom5MiB", `
method: POST
url: %s/upload
body: {payload: {kind: random, size: 5MiB, as: upload}}
assert: {status: [201]}`, 5 << 20},
	} {
		b.Run(bc.name, func(b *testing.B) {
			c := benchConfig(b, fmt.Sprintf(bc.src, srv.URL))
			b.ReportAllocs()
			b.SetBytes(bc.bytes)
			for b.Loop() {
				if res := (Module{}).Run(context.Background(), c, env); res.Err != nil {
					b.Fatal(res.Err)
				}
			}
		})
	}
}

// BenchmarkResponse reads and checks a response body without a network.
func BenchmarkResponse(b *testing.B) {
	page := []byte("<html><body>" + strings.Repeat("<p>All systems operational, nothing to see here.</p>\n", 5000) + "version v1.24.3</body></html>")
	for _, bc := range []struct {
		name, src string
		body      []byte
	}{
		{"smallJSON", `{url: "http://x", assert: {jsonpath: {$.user: synthetic}}, capture: {id: {jsonpath: $.id}}}`,
			[]byte(`{"user":"synthetic","id":"0123456789abcdef"}`)},
		{"list1000", `{url: "http://x", capture: {leftovers: {jsonpath: "$[?(@.name =~ /^synthetic-/)].id", all: true}}}`, projectList(1000)},
		{"contains", `{url: "http://x", assert: {contains: "version v1."}}`, page},
		{"matches", `{url: "http://x", assert: {matches: "version v[0-9]+"}}`, page},
	} {
		b.Run(bc.name, func(b *testing.B) {
			c := benchConfig(b, bc.src)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}}
			b.ReportAllocs()
			b.SetBytes(int64(len(bc.body)))
			for b.Loop() {
				rb, err := readBody(struct{ io.Reader }{bytes.NewReader(bc.body)}, int64(len(bc.body)), c.needsBody(), false, false, 0)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := c.check(resp, rb); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
