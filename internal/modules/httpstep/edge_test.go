package httpstep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/vars"
)

// serve starts a loopback server that lives as long as the test.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// answer serves one fixed body.
func answer(t *testing.T, body string) string {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
}

// static validates a step config the way the engine does at startup, with
// templates unrendered.
func static(t *testing.T, src string) error {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	c := &Config{}
	if err := module.DecodeStatic(doc.Content[0], c); err != nil {
		return err
	}
	return Module{}.Validate(c)
}

func secretVars(secrets ...string) *vars.Vars {
	v := vars.New()
	for i, s := range secrets {
		v.Set(fmt.Sprintf("s%d", i), vars.Value{Raw: s, Secret: true})
	}
	return v
}

func runWith(t *testing.T, v *vars.Vars, c *Config) error {
	t.Helper()
	err := Module{}.Run(context.Background(), c, &module.Env{Vars: v, HTTPClient: &http.Client{}}).Err
	if err == nil {
		t.Fatal("expected a failing step")
	}
	return fmt.Errorf("%s", v.Redact(err.Error())) // what the engine does next
}

// The body of a 101 is the raw connection, which ignores the context: the step
// timeout did not end a read from it, and the cycle never finished.
func TestSwitchingProtocolsDoesNotHang(t *testing.T) {
	hold := make(chan struct{})
	u := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		<-hold
	})
	t.Cleanup(func() { close(hold) }) // before the server's own cleanup, which waits for the handler
	done := make(chan module.Result, 1)
	go func() {
		c := config(t, "url: "+u+"\nheaders: {Connection: Upgrade, Upgrade: websocket}\nassert: {status: [101], headers: {Upgrade: websocket}}")
		done <- run(t, nil, c)
	}()
	select {
	case res := <-done:
		if res.Err != nil {
			t.Error(res.Err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the step never ends")
	}
}

func TestNumericFilters(t *testing.T) {
	u := answer(t, `{"files":[{"id":1,"size":5,"name":"a"},{"id":2,"size":7.5,"name":"b"},{"id":9007199254740993,"size":5.0,"name":"c"}]}`)
	for path, want := range map[string][]any{
		`$.files[?(@.id == 2)].name`:                {"b"},
		`$.files[?(@.id == 9007199254740993)].name`: {"c"},
		`$.files[?(@.size != 5)].name`:              {"b"},
		`$.files[?(@.size > 5)].name`:               {"b"},
		`$.files[?(@.size >= 5)].name`:              {"a", "b", "c"},
		`$.files[?(@.size < 7.6)].name`:             {"a", "b", "c"},
		`$.files[?(@.name == 'a')].id`:              {json.Number("1")},
		`$.files[?(@.id == 3)].name`:                {},
	} {
		res := run(t, nil, config(t, "url: "+u+"\ncapture: {got: {all: true, jsonpath: \""+path+"\"}}"))
		if res.Err != nil {
			t.Errorf("%s: %v", path, res.Err)
		} else if got := res.Captured["got"].Raw; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
}

// "A capture takes the first match": the first in the document, every time.
func TestFirstMatchFollowsTheDocument(t *testing.T) {
	u := answer(t, `{"zeta":{"id":1},"alpha":{"id":2},"mid":{"id":3},"beta":{"id":4},"omega":[{"id":5}]}`)
	c := config(t, "url: "+u+"\ncapture: {any: {jsonpath: '$.*.id'}, deep: {jsonpath: $..id}, all: {jsonpath: '$.*.id', all: true}}")
	for range 20 {
		res := run(t, nil, c)
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		if got := res.Captured["any"].Raw; got != json.Number("1") {
			t.Fatalf("$.*.id = %v, want the first of the document", got)
		}
		if got := fmt.Sprint(res.Captured["all"].Raw); got != "[1 2 3 4]" {
			t.Fatalf("all of $.*.id = %s", got)
		}
		first := res.Captured["deep"].Raw
		if again := run(t, nil, c).Captured["deep"].Raw; first != again {
			t.Fatalf("$..id is %v, then %v", first, again)
		}
	}
}

func TestCapturedValuesStayExact(t *testing.T) {
	u := answer(t, `{"price":1.50,"exp":1e3,"big":123456789012345678901234567890,"neg":-0,"obj":{"b":1.10,"a":[2.0,null,true,"x"]},"s":"1.50","nul":null}`)
	res := run(t, nil, config(t, "url: "+u+"\ncapture: {price: {jsonpath: $.price}, exp: {jsonpath: $.exp}, big: {jsonpath: $.big}, neg: {jsonpath: $.neg}, obj: {jsonpath: $.obj}, s: {jsonpath: $.s}, nul: {jsonpath: $.nul}}"))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := map[string]any{
		"price": json.Number("1.50"), "exp": json.Number("1e3"), "big": json.Number("123456789012345678901234567890"), "neg": json.Number("-0"),
		"obj": map[string]any{"b": json.Number("1.10"), "a": []any{json.Number("2.0"), nil, true, "x"}}, "s": "1.50", "nul": nil,
	}
	for name, w := range want {
		if got := res.Captured[name].Raw; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v, want %#v", name, got, w)
		}
	}
}

func TestJSONValuesCompareByMeaning(t *testing.T) {
	u := answer(t, `{"five":5.0,"thousand":1e3,"half":0.50,"zero":-0.0,"id":9007199254740993,"obj":{"404":"x","n":2.0},"list":[1.0,2],"s":"5","t":true,"nul":null}`)
	for want, ok := range map[string]bool{
		"$.five: 5":              true,
		"$.five: 5.0":            true,
		"$.five: 6":              false,
		"$.five: '5'":            false,
		"$.thousand: 1000":       true,
		"$.half: 0.5":            true,
		"$.zero: 0":              true,
		"$.id: 9007199254740993": true,
		"$.id: 9007199254740992": false,
		"$.obj: {404: x, n: 2}":  true,
		"$.obj: {404: x, n: 3}":  false,
		"$.obj: {404: x}":        false,
		"$.list: [1, 2.0]":       true,
		"$.list: [2, 1]":         false,
		"$.s: '5'":               true,
		"$.s: 5":                 false,
		"$.t: true":              true,
		"$.t: 'true'":            false,
		"$.nul: null":            true,
		"$.nul: ''":              false,
		"$.nul: 0":               false,
	} {
		err := run(t, nil, config(t, "url: "+u+"\nassert: {jsonpath: {"+want+"}}")).Err
		if ok != (err == nil) {
			t.Errorf("assert %s: err = %v, want pass = %v", want, err, ok)
		}
	}
}

func TestJSONBodyWithNonStringKeys(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	res := run(t, nil, config(t, "method: POST\nurl: "+u+"\nbody: {json: {codes: {404: missing, true: [{1: one}]}, n: 5}}\nassert: {jsonpath: {$: {codes: {'404': missing, 'true': [{'1': one}]}, n: 5}}}"))
	if res.Err != nil {
		t.Error(res.Err)
	}
}

func TestJSONDocumentLimits(t *testing.T) {
	pad := func(size int) string { return `{"a":1}` + strings.Repeat(" ", size-7) }
	for name, tc := range map[string]struct{ body, wantErr string }{
		"exactly the limit":   {pad(maxJSON), ""},
		"one byte over":       {pad(maxJSON + 1), "too large for jsonpath"},
		"empty":               {"", "response is not JSON: EOF"},
		"cut short":           {`{"a":1`, "response is not JSON: unexpected EOF"},
		"cut in a string":     {`{"a":"x`, "response is not JSON: unexpected EOF"},
		"trailing brace":      {`{"a":1}}`, "response is not JSON"},
		"two documents":       {`{"a":1}{"a":2}`, "data after the first value"},
		"trailing comma":      {`{"a":1,}`, "response is not JSON"},
		"byte order mark":     {"\ufeff" + `{"a":1}`, "response is not JSON"},
		"last duplicate wins": {`{"a":2,"a":1}`, ""},
		"deep, but valid":     {`{"a":1,"b":` + strings.Repeat("[", 99) + strings.Repeat("]", 99) + `}`, ""},
		"one level too deep":  {`{"a":1,"b":` + strings.Repeat("[", 101) + strings.Repeat("]", 101) + `}`, "nested deeper than 100 levels"},
		"absurdly deep":       {`{"a":1,"b":` + strings.Repeat("[", 400_000) + strings.Repeat("]", 400_000) + `}`, "response is not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t, nil, config(t, "url: "+answer(t, tc.body)+"\nassert: {jsonpath: {$.a: 1}}")).Err
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %.200v, want %q", err, tc.wantErr)
			}
		})
	}
}

// An expected digest that renders empty used to skip the check altogether.
func TestEmptyExpectedDigestFails(t *testing.T) {
	for _, field := range []string{"sha256", "sha256_header", "contains", "matches"} {
		err := yaml.Unmarshal([]byte("url: http://h\nassert: {"+field+": ''}"), &Config{}) // what the engine does with a rendered step
		if err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Errorf("%s: err = %v, want a failure", field, err)
		}
	}
}

func TestDigestHeaderSplitOverLines(t *testing.T) {
	const content = "hello world"
	sum := sha256.Sum256([]byte(content))
	u := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Content-Digest"] = []string{"sha-512=:AAAA:", "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"}
		w.Header()["X-Bad"] = []string{"nope", "neither"}
		_, _ = io.WriteString(w, content)
	})
	if err := run(t, nil, config(t, "url: "+u+"\nassert: {sha256_header: Content-Digest}")).Err; err != nil {
		t.Error(err)
	}
	if err := run(t, nil, config(t, "url: "+u+"\nassert: {sha256_header: X-Bad}")).Err; err == nil || !strings.Contains(err.Error(), "not a SHA-256 digest") {
		t.Errorf("err = %v", err)
	}
}

func TestHostHeader(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) })
	if err := run(t, nil, config(t, "url: "+u+"\nheaders: {host: tenant.example.com}\nassert: {contains: tenant.example.com}")).Err; err != nil {
		t.Errorf("the Host header is not sent: %v", err)
	}
	if err := run(t, nil, config(t, "url: "+u+"\nassert: {contains: 127.0.0.1}")).Err; err != nil {
		t.Errorf("default: %v", err)
	}
}

// "Phases of the last network request of the step", not the first hop's DNS and
// connect next to the last hop's end.
func TestPhasesAreThoseOfTheLastHop(t *testing.T) {
	last := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/end", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	slow := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		http.Redirect(w, r, last+"/end", http.StatusFound)
	})
	res := run(t, nil, config(t, "url: "+slow))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if w := res.Phases["wait"]; w > 100*time.Millisecond {
		t.Errorf("wait = %s, that is the redirect, not the last request", w)
	}
	if d := res.Phases["transfer"]; d > 100*time.Millisecond {
		t.Errorf("transfer = %s, it includes the second request", d)
	}
	if res.Phases["total"] < 150*time.Millisecond {
		t.Errorf("total = %s, want the whole step", res.Phases["total"])
	}
	// The second hop reuses the connection of the first.
	if res := run(t, nil, config(t, "url: "+last+"/moved")); res.Err != nil || res.Phases["connect"] != 0 {
		t.Errorf("reused connection: connect = %s, err = %v", res.Phases["connect"], res.Err)
	}
}

func TestUploadRateSurvivesARedirect(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "/done", http.StatusSeeOther)
		}
	})
	res := run(t, nil, config(t, "method: POST\nurl: "+u+"\nbody: {payload: {kind: random, size: 1MiB, as: up}}"))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if tr := res.Transfers[0]; tr.Bytes != 1<<20 || tr.Duration <= 0 {
		t.Errorf("upload = %+v", tr)
	}
}

func TestStaticValidation(t *testing.T) {
	for name, tc := range map[string]struct{ cfg, wantErr string }{
		"no url":                          {"method: GET", "url is required"},
		"templated url":                   {`url: "{{ .vars.base }}/x"`, ""},
		"templated scheme":                {`url: "{{ .vars.scheme }}://h"`, ""},
		"templated status":                {`{url: "http://h", assert: {status: "{{ .vars.codes }}"}}`, ""},
		"on_status with templated status": {`{url: "http://h", assert: {status: [200, "{{ .vars.code }}"], on_status: {404: {contains: x}}}}`, ""},
		"on_status not accepted":          {`{url: "http://h", assert: {status: [200], on_status: {404: {contains: x}}}}`, "on_status 404: not an accepted status"},
		"status 99":                       {`{url: "http://h", assert: {status: [99]}}`, "status 99"},
		"status 100":                      {`{url: "http://h", assert: {status: [100]}}`, ""},
		"status 599":                      {`{url: "http://h", assert: {status: [599]}}`, ""},
		"status 600":                      {`{url: "http://h", assert: {status: [600]}}`, "status 600"},
		"negative size":                   {`{url: "http://h", assert: {size: -1}}`, "size"},
		"empty body expected":             {`{url: "http://h", assert: {size: 0}}`, ""},
		"templated size":                  {`{url: "http://h", assert: {size: "{{ .vars.up.size }}"}}`, ""},

		"unknown key in a part":           {`{url: "http://h", body: {multipart: {f: {value: x, filname: y}}}}`, "filname not found"},
		"unknown key in a payload":        {`{url: "http://h", body: {multipart: {f: {payload: {kind: zip, size: 1, aas: up}}}}}`, "aas not found"},
		"unknown key in a raw payload":    {`{url: "http://h", body: {payload: {kind: zip, size: 1, aas: up}}}`, "aas not found"},
		"unknown key in a header check":   {`{url: "http://h", assert: {headers: {X: {equal: a}}}}`, "equal not found"},
		"duplicate key in a header check": {`{url: "http://h", assert: {headers: {X: {equals: a, equals: b}}}}`, "already defined"},

		"payload without size":    {`{url: "http://h", body: {payload: {kind: zip}}}`, "size must be between 1 byte and 4GiB"},
		"payload of 0 bytes":      {`{url: "http://h", body: {payload: {kind: zip, size: 0}}}`, "size must be between 1 byte and 4GiB"},
		"payload in a part, 0":    {`{url: "http://h", body: {multipart: {f: {payload: {kind: zip, size: 0}}}}}`, "size must be between 1 byte and 4GiB"},
		"payload of 1 byte":       {`{url: "http://h", body: {payload: {kind: zip, size: 1}}}`, ""},
		"payload of 4GiB":         {`{url: "http://h", body: {payload: {kind: zip, size: 4GiB}}}`, ""},
		"payload over 4GiB":       {`{url: "http://h", body: {payload: {kind: zip, size: 4294967297}}}`, "size must be between 1 byte and 4GiB"},
		"payload with templates":  {`{url: "http://h", body: {payload: {kind: "{{ .vars.k }}", size: "{{ .vars.n }}"}}}`, ""},
		"templated payload size":  {`{url: "http://h", body: {payload: {kind: zip, size: "{{ .vars.n }}MiB"}}}`, ""},
		"payload without kind":    {`{url: "http://h", body: {payload: {size: 1}}}`, `unknown payload kind ""`},
		"json and text":           {`{url: "http://h", body: {json: {}, text: x}}`, "only one of"},
		"capture all of a header": {`{url: "http://h", capture: {a: {header: X, all: true}}}`, "all needs jsonpath"},
		"absent and equals":       {`{url: "http://h", assert: {headers: {X: {absent: true, equals: a}}}}`, "absent cannot be combined"},
		"header check of nothing": {`{url: "http://h", assert: {headers: {X: {}}}}`, "set one of"},
		"bad header regexp":       {`{url: "http://h", assert: {headers: {X: {matches: "["}}}}`, "matches"},
		"templated header regexp": {`{url: "http://h", assert: {headers: {X: {matches: "[{{ .vars.c }}]"}}}}`, ""},
		"bad regexp on a status":  {`{url: "http://h", assert: {on_status: {200: {matches: "("}}}}`, "on_status 200 matches"},
		"ftp url":                 {"url: ftp://h/x", "want http or https"},
		"url without a host":      {"url: 'http:///x'", "want http or https"},
	} {
		t.Run(name, func(t *testing.T) {
			err := static(t, tc.cfg)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A payload size only known at run time gets the same check there.
func TestRenderedPayloadSizeIsChecked(t *testing.T) {
	u := answer(t, "")
	for _, size := range []string{"0", "5GiB", "'{{ .vars.left }}'"} {
		err := run(t, nil, config(t, "method: PUT\nurl: "+u+"\nbody: {payload: {kind: random, size: "+size+"}}")).Err
		if err == nil || !strings.Contains(err.Error(), "size must be between 1 byte and 4GiB") {
			t.Errorf("size %s: err = %v", size, err)
		}
	}
}

func TestMultipartPartHeaders(t *testing.T) {
	type part struct{ Name, File, Type, Body string }
	var got []part
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got = nil
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for {
			p, err := mr.NextPart()
			if err != nil {
				return
			}
			b, _ := io.ReadAll(p)
			got = append(got, part{p.FormName(), p.FileName(), p.Header.Get("Content-Type"), string(b)})
		}
	})
	res := run(t, nil, config(t, `
method: POST
url: `+u+`
body:
  multipart:
    a: plain
    b: {value: '{"k":1}', content_type: application/json}
    c: {value: x, filename: "Capture d’écran\u202f10.png"}
    d: {value: x, filename: 'say "hi" \o.txt', content_type: text/plain}
    'e"\': {value: y, content_type: text/csv}
    f: {value: ""}
    g: {payload: {kind: png, size: 1KiB}, filename: g.png}
`))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []part{
		{"a", "", "", "plain"},
		{"b", "", "application/json", `{"k":1}`},
		{"c", "Capture d’écran\u202f10.png", "application/octet-stream", "x"},
		{"d", `say "hi" \o.txt`, "text/plain", "x"},
		{`e"\`, "", "text/csv", "y"},
		{"f", "", "", ""},
	}
	if len(got) != len(want)+1 {
		t.Fatalf("parts = %+v", got)
	}
	if !slices.Equal(got[:len(want)], want) {
		t.Errorf("parts:\n got %q\nwant %q", got[:len(want)], want)
	}
	if g := got[len(want)]; g.File != "g.png" || g.Type != "image/png" || !strings.HasPrefix(g.Body, "\x89PNG") {
		t.Errorf("payload part = %q %q", g.File, g.Type)
	}
}

// "Error messages include at most the first 200 bytes of the response body,
// with every secret masked."
func TestSecretsMaskedInExcerpts(t *testing.T) {
	const secret = "sk-live-0123456789"
	echo := func(body string) string {
		return serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = io.WriteString(w, body)
		})
	}
	for name, body := range map[string]string{
		"cut by the limit":        strings.Repeat("x", excerptLen-10) + secret + " tail",
		"cut after 4 characters":  strings.Repeat("x", excerptLen-4) + secret,
		"ends at the limit":       strings.Repeat("x", excerptLen-len(secret)) + secret + " tail",
		"starts at the beginning": secret,
	} {
		err := runWith(t, secretVars(secret), config(t, "url: "+echo(body)))
		if strings.Contains(err.Error(), "sk-l") || !strings.Contains(err.Error(), "***") {
			t.Errorf("%s: %v", name, err)
		}
	}
	const key = "-----BEGIN KEY-----\nMIIabcdef\nghijkl==\n-----END KEY-----"
	if err := runWith(t, secretVars(key), config(t, "url: "+echo("got "+key))); strings.Contains(err.Error(), "MII") {
		t.Errorf("multi-line secret: %v", err)
	}
	// No secret, nothing to mask: the excerpt stays readable.
	if err := runWith(t, secretVars(secret), config(t, "url: "+echo("line1\nline2 sk"))); !strings.HasSuffix(err.Error(), "body: line1 line2 sk") {
		t.Errorf("plain excerpt: %v", err)
	}
}

func TestUserinfoCredentialsMasked(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "bad credentials: "+r.Header.Get("Authorization"))
	})
	const secret = "sk-live-0123456789"
	withUser := strings.Replace(u, "http://", "http://bob:"+secret+"@", 1)
	err := runWith(t, secretVars(secret), config(t, "url: "+withUser))
	if token := base64.StdEncoding.EncodeToString([]byte("bob:" + secret)); strings.Contains(err.Error(), token[6:]) || !strings.Contains(err.Error(), "***") {
		t.Errorf("err = %v", err)
	}
}

func TestSecretInURLPathMasked(t *testing.T) {
	const secret = "pa ss/word é"
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	err := runWith(t, secretVars(secret), config(t, "url: '"+srv.URL+"/k/"+secret+"/x'"))
	if leak := (&url.URL{Path: secret}).EscapedPath(); strings.Contains(err.Error(), leak) || !strings.Contains(err.Error(), "/k/***/x") {
		t.Errorf("err = %v", err)
	}
}

func TestTextAssertionLimits(t *testing.T) {
	body := strings.Repeat("a", maxJSON-1) + "z"
	exact := answer(t, body)
	over := answer(t, body+"z")
	if err := run(t, nil, config(t, "url: "+exact+"\nassert: {contains: az, matches: 'z$'}")).Err; err != nil {
		t.Errorf("a body of exactly the limit: %.100v", err)
	}
	if err := run(t, nil, config(t, "url: "+over+"\nassert: {contains: az}")).Err; err == nil || !strings.Contains(err.Error(), "too large for text assertion") {
		t.Errorf("one byte over: %.100v", err)
	}
	// A body over the limit is only a problem for the steps that search it.
	if err := run(t, nil, config(t, "url: "+over+"\nassert: {size: "+fmt.Sprint(len(body)+1)+"}")).Err; err != nil {
		t.Errorf("size of a large body: %.100v", err)
	}
}

func TestTruncatedBodyFails(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nonly this")
		_ = rw.Flush()
	})
	if err := run(t, nil, config(t, "url: "+u)).Err; err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("err = %v", err)
	}
}

func TestRedirectLimit(t *testing.T) {
	hops := 0
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &n)
		hops++
		if n > 0 {
			http.Redirect(w, r, fmt.Sprintf("/%d", n-1), http.StatusFound)
		}
	})
	if err := run(t, nil, config(t, "url: "+u+"/9")).Err; err != nil {
		t.Errorf("9 hops: %v", err)
	}
	hops = 0
	if err := run(t, nil, config(t, "url: "+u+"/50")).Err; err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("an endless redirect: err = %v", err)
	}
	if hops > 11 {
		t.Errorf("%d requests sent", hops)
	}
}

func TestCookiesLastForTheCycle(t *testing.T) {
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err == nil {
			_, _ = io.WriteString(w, c.Value)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "s-1"})
	})
	j, _ := cookiejar.New(nil)
	jar := &http.Client{Jar: j}
	if err := run(t, jar, config(t, "url: "+u)).Err; err != nil {
		t.Fatal(err)
	}
	if err := run(t, jar, config(t, "url: "+u+"\nassert: {contains: s-1}")).Err; err != nil {
		t.Error(err)
	}
}

func TestCancelledAtEveryStage(t *testing.T) {
	hang := func(stage func(http.ResponseWriter, *http.Request)) string {
		return serve(t, func(w http.ResponseWriter, r *http.Request) {
			stage(w, r)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
	}
	stalled := make(chan struct{})
	upload := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.CopyN(io.Discard, r.Body, 10)
		<-stalled // a server does not notice a gone client with a body left to read
	})
	t.Cleanup(func() { close(stalled) })
	for name, src := range map[string]string{
		"waiting for headers":       "url: " + serve(t, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }),
		"in the middle of the body": "url: " + hang(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"a":`) }) + "\nassert: {jsonpath: {$.a: 1}}",
		"in a download":             "url: " + hang(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte("x"), 100_000)) }) + "\nassert: {size: 200000}",
		"in an upload":              "method: PUT\nurl: " + upload + "\nbody: {payload: {kind: random, size: 64MiB, as: up}}",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()
			start := time.Now()
			res := Module{}.Run(ctx, config(t, src), &module.Env{Vars: vars.New(), HTTPClient: &http.Client{Transport: &http.Transport{}}})
			if res.Err == nil || len(res.Captured) > 0 {
				t.Errorf("res = %+v, want an error and nothing captured", res)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %s", took)
			}
		})
	}
}

func TestParseDigest(t *testing.T) {
	sum := sha256.Sum256([]byte("hello world"))
	hx, b64 := hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(sum[:])
	for in, ok := range map[string]bool{
		hx: true, strings.ToUpper(hx): true, b64: true, " " + hx + " ": true,
		"sha-256=:" + b64 + ":": true, "SHA-256=" + b64: true, "sha-512=:AAAA:, sha-256=:" + b64 + ":": true, "sha-256=:" + b64 + ":,md5=:AAAA:": true,
		"": false, hx[1:]: false, hx + "0": false, b64[1:]: false, "sha-512=:" + b64 + ":": false, "sha-256=": false, "sha-256": false, `"` + hx + `"`: false,
	} {
		got, err := parseDigest(in)
		if ok && (err != nil || got != hx) || !ok && err == nil {
			t.Errorf("parseDigest(%q) = %q, %v, want ok = %v", in, got, err, ok)
		}
	}
}

func FuzzParseDigest(f *testing.F) {
	sum := sha256.Sum256(nil)
	f.Add("sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":")
	f.Add(hex.EncodeToString(sum[:]))
	f.Add("a=b, sha-256=x,,=")
	f.Fuzz(func(t *testing.T, s string) {
		got, err := parseDigest(s)
		if b, herr := hex.DecodeString(got); err == nil && (herr != nil || len(b) != sha256.Size || got != strings.ToLower(got)) {
			t.Fatalf("parseDigest(%q) = %q", s, got)
		}
	})
}

// The response parser must accept what encoding/json accepts and nothing else.
func FuzzResponseJSON(f *testing.F) {
	for _, s := range []string{`{"a":[1,2.50,{"b":null}],"a":true}`, `[1,]`, `{"a":1}}`, ` "x" `, `-0`, `1e999`, `{"\ud800":1}`, `[[[]`, "\xff"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var want any
		werr := dec.Decode(&want)
		if werr == nil {
			if _, err := dec.Token(); err != io.EOF {
				werr = fmt.Errorf("trailing data")
			}
		}
		doc, err := (&respBody{head: b}).json()
		if (err == nil) != (werr == nil) {
			t.Fatalf("%q: err = %v, encoding/json says %v", b, err, werr)
		}
		if err != nil {
			return
		}
		got, err := first(doc, "$")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q = %#v, %v, want %#v", b, got, err, want)
		}
	})
}

// A login that fails one of its checks quotes the response, and with it the
// token the step was about to capture as secret.
func TestSecretsTheStepCapturesAreMasked(t *testing.T) {
	const token = "tok-0123456789"
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Session", "ses-0123456789")
		if r.URL.Path == "/500" {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = io.WriteString(w, `{"token":"`+token+`","expires":60,"keys":["key-aaaa","key-bbbb"]}`)
	})
	for name, src := range map[string]string{
		"assertion":       u + "\nassert: {jsonpath: {$.expires: 3600}}",
		"other capture":   u + "\ncapture: {token: {jsonpath: $.token, secret: true}, user: {jsonpath: $.user}}",
		"status":          u + "/500",
		"text":            u + "\nassert: {contains: nope}",
		"header":          u + "\nassert: {headers: {X-Session: other}}",
		"header contains": u + "\nassert: {headers: {X-Session: {contains: other}}}",
	} {
		c := config(t, "url: "+src)
		if c.Capture == nil {
			c.Capture = map[string]Capture{"token": {JSONPath: "$.token", Secret: true}}
		}
		c.Capture["session"] = Capture{Header: "X-Session", Secret: true}
		c.Capture["keys"] = Capture{JSONPath: "$.keys[*]", All: true, Secret: true}
		c.Capture["gone"] = Capture{JSONPath: "$.gone", Secret: true}
		err := runWith(t, vars.New(), c)
		for _, secret := range []string{token, "ses-0123456789", "key-aaaa", "key-bbbb"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: %s leaked: %v", name, secret, err)
			}
		}
	}
}
