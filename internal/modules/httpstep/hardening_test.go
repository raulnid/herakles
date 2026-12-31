package httpstep

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	hconfig "github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/vars"
)

// reasons is an engine.Observer that keeps what the log and the report would show.
type reasons struct {
	mu  sync.Mutex
	out []string
}

func (r *reasons) StepStart(engine.StepReport)   {}
func (r *reasons) LaborEnd(engine.LaborReport)   {}
func (r *reasons) CycleEnd(c engine.CycleReport) {}
func (r *reasons) StepEnd(s engine.StepReport) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.out = append(r.out, fmt.Sprintf("%s %s: %s", s.Step, s.Status, s.Reason))
}

// journey runs steps (YAML flow mappings) in a real cycle, with key as the
// file variable .vars.key, and returns one line per step.
func journey(t *testing.T, key string, steps ...string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(f, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := hconfig.Parse([]byte("vars: {key: {file: " + f + "}}\ntargets: [{name: dev}]\nlabors: [{name: l, steps: [" + strings.Join(steps, ", ") + "]}]"))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Validate(c); err != nil {
		t.Fatal(err)
	}
	r := &reasons{}
	engine.New(c, r).Once(context.Background())
	return strings.Join(r.out, "\n")
}

func serve(t *testing.T, f http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	return s.URL
}

// raw answers every connection with resp and then keeps it open.
func raw(t *testing.T, resp string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			_, _ = c.Read(make([]byte, 4096))
			_, _ = io.WriteString(c, resp)
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestProtocolSwitchDoesNotHang(t *testing.T) {
	url := raw(t, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
	for name, tc := range map[string]struct{ assert, want string }{
		"rejected by default": {"", "status 101, want 2xx"},
		"accepted":            {"\nassert: {status: [101]}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			c := config(t, "url: "+url+tc.assert)
			go func() {
				done <- Module{}.Run(ctx, c, &module.Env{Vars: vars.New(), HTTPClient: &http.Client{}}).Err
			}()
			select {
			case err := <-done:
				if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("err = %v, want %q", err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("a step with a 200ms timeout is still running after 3s")
			}
		})
	}
}

func TestFreshSecretMaskedWhenItsStepFails(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Session", "header-fresh-secret")
		switch r.URL.Path {
		case "/broken":
			_, _ = io.WriteString(w, `{"token":"tok-fresh-secret",}`)
		case "/cut":
			_, _ = io.WriteString(w, `{"pad":"`+strings.Repeat("x", 170)+`","token":"tok-fresh-secret"}`)
		case "/php":
			_, _ = io.WriteString(w, `{"token":"tok\/fresh-secret"}`)
		default:
			_, _ = io.WriteString(w, `{"token":"tok-fresh-secret","expires_in":60}`)
		}
	})
	for name, step := range map[string]string{
		"assert jsonpath":  `url: "` + url + `", capture: {a: {jsonpath: $.token, secret: true}}, assert: {jsonpath: {$.expires_in: 3600}}`,
		"assert the token": `url: "` + url + `", capture: {a: {jsonpath: $.token, secret: true}}, assert: {jsonpath: {$.token: x}}`,
		"another capture":  `url: "` + url + `", capture: {a: {jsonpath: $.token, secret: true}, b: {jsonpath: $.refresh}}`,
		"status":           `url: "` + url + `", capture: {a: {jsonpath: $.token, secret: true}}, assert: {status: [201]}`,
		"header":           `url: "` + url + `", capture: {a: {header: X-Session, secret: true}}, assert: {headers: {X-Session: {matches: "^v2"}}}`,
		"malformed JSON":   `url: "` + url + `/broken", capture: {a: {jsonpath: $.token, secret: true}}`,
		"cut by excerpt":   `url: "` + url + `/cut", capture: {a: {jsonpath: $.token, secret: true}, b: {jsonpath: $.refresh}}`,
		"escaped slash":    `url: "` + url + `/php", capture: {a: {jsonpath: $.token, secret: true}, b: {jsonpath: $.refresh}}`,
	} {
		out := journey(t, "unused", `{name: s, http: {`+step+`}}`)
		if !strings.Contains(out, "s failed") || strings.Contains(out, "fresh-") {
			t.Errorf("%s: %s", name, out)
		}
	}
	// Bodies that are not JSON stay visible: an error page is what one needs to debug.
	html := serve(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "<html>bad gateway</html>", 502) })
	if out := journey(t, "unused", `{name: s, http: {url: "`+html+`", capture: {a: {jsonpath: $.token, secret: true}}}}`); !strings.Contains(out, "bad gateway") {
		t.Errorf("error page hidden: %s", out)
	}
}

func TestExcerptMasksCutAndMultilineSecrets(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		http.Error(w, r.URL.Query().Get("pad")+string(b), http.StatusInternalServerError)
	})
	const long = "sk-live-0123456789abcdefghijklmnopqrstuvwxyz"
	for _, pad := range []int{0, 156, 157, 170, 192, 199, 200} {
		out := journey(t, long, `{name: s, http: {method: POST, url: "`+url+`/?pad=`+strings.Repeat("P", pad)+`", body: {text: "{{ .vars.key }}"}}}`)
		if strings.Contains(out, "sk") {
			t.Errorf("secret after %d bytes: %s", pad, out)
		}
	}
	out := journey(t, "-----BEGIN KEY-----\nMIIEmaterial\n-----END KEY-----\n", `{name: s, http: {method: POST, url: "`+url+`", body: {text: "{{ .vars.key }}"}}}`)
	if strings.Contains(out, "MIIEmaterial") {
		t.Errorf("multi-line secret: %s", out)
	}
}

// leaksBase64 reports whether some token of out decodes to text with secret,
// whatever the alignment.
func leaksBase64(out, secret string) bool {
	for _, tok := range strings.FieldsFunc(out, func(r rune) bool { return strings.ContainsRune(" \"';:=", r) }) {
		for off := range min(4, len(tok)) {
			for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
				if b, _ := enc.DecodeString(tok[off:]); strings.Contains(string(b), secret) {
					return true
				}
			}
		}
	}
	return false
}

func TestSecretInsideBase64IsMasked(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad: "+r.Header.Get("Authorization")+" "+r.Header.Get("X-Auth"), http.StatusUnauthorized)
	})
	for name, step := range map[string]string{
		"userinfo":  `url: "` + strings.Replace(url, "http://", "http://bob:{{ .vars.key }}@", 1) + `"`,
		"base64":    `url: "` + url + `", headers: {X-Auth: "{{ printf \"bob:%s\" .vars.key | base64 }}"}`,
		"base64url": `url: "` + url + `", headers: {X-Auth: "{{ printf \"bob:%s:x\" .vars.key | base64url }}"}`,
	} {
		out := journey(t, "super-secret-pass", `{name: s, http: {`+step+`}}`)
		if !strings.Contains(out, "bad: ") || leaksBase64(out, "secret") {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestParserErrorsDoNotQuotePartOfASecret(t *testing.T) {
	for name, tc := range map[string]struct{ key, step, leak string }{
		"url userinfo": {"hunter22long/rest", `url: "http://svc:{{ .vars.key }}@127.0.0.1:1/"`, "hunter22"},
		"url path":     {"correct horse/battery", `url: "http://127.0.0.1:1/{{ .vars.key }}/x"`, "horse"},
		"yaml type":    {"token-value-12345678", `url: "http://127.0.0.1:1/", assert: {size: "{{ .vars.key }}"}`, "token-"},
	} {
		out := journey(t, tc.key, `{name: s, http: {`+tc.step+`}}`)
		if !strings.Contains(out, "s failed") || strings.Contains(out, tc.leak) {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestErrorsAreBounded(t *testing.T) {
	big := strings.Repeat("a", 900<<10)
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/header" {
			w.Header().Set("X-V", big)
		}
		_, _ = io.WriteString(w, `{"v":"`+big+`"}`)
	})
	for name, step := range map[string]string{
		"jsonpath":  `url: "` + url + `", assert: {jsonpath: {$.v: x}}`,
		"header":    `url: "` + url + `/header", assert: {headers: {X-V: x}}`,
		"not HTTP":  `url: "` + raw(t, big+"\r\n\r\n") + `"`,
		"sha256 of": `url: "` + url + `/header", assert: {sha256_header: X-V}`,
	} {
		out := journey(t, "unused", `{name: s, http: {`+step+`}}`)
		if !strings.Contains(out, "s failed") || len(out) > 4096 {
			t.Errorf("%s: the server wrote %d bytes into one log line", name, len(out))
		}
	}
}

// Redaction runs outside the step timeout, on secrets and texts the server chose.
func TestRedactingManySecretsIsFast(t *testing.T) {
	var distinct, nested strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&distinct, `"%05d",`, i)
	}
	for i := 4; i < 900; i++ {
		nested.WriteString(`"` + strings.Repeat("a", i) + `",`)
	}
	for name, list := range map[string]string{"distinct": distinct.String(), "one inside the other": nested.String()} {
		url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ids":[`+strings.TrimSuffix(list, ",")+`],"v":"`+strings.Repeat("a", 400<<10)+`"}`)
		})
		const capture = `capture: {ids: {jsonpath: "$.ids[*]", all: true, secret: true}}`
		const assert = `assert: {jsonpath: {$.v: x}}`
		for _, steps := range [][]string{
			{`{name: s, http: {url: "` + url + `", ` + capture + `, ` + assert + `}}`},
			{`{name: login, http: {url: "` + url + `", ` + capture + `}}`, `{name: s, http: {url: "` + url + `", ` + assert + `}}`},
		} {
			start := time.Now()
			out := journey(t, "unused", steps...)
			if took := time.Since(start); took > 5*time.Second || !strings.Contains(out, "s failed") {
				t.Errorf("%s, %d steps: ended after %s: %.80s", name, len(steps), took, out)
			}
		}
	}
}

func TestRedirectBackToOriginKeepsSecretsStripped(t *testing.T) {
	var got http.Header
	var origin string
	other := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, origin+"/chosen-by-other", http.StatusFound)
	})
	origin = serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chosen-by-other" {
			got = r.Header.Clone()
			return
		}
		http.Redirect(w, r, other, http.StatusFound)
	})
	v := vars.New()
	v.Set("key", vars.Value{Raw: "secret-key-123", Secret: true})
	res := Module{}.Run(context.Background(), config(t, "url: "+origin+"\nheaders: {X-Api-Key: secret-key-123, Authorization: Bearer x, X-Trace: plain}"), &module.Env{Vars: v, HTTPClient: &http.Client{}})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if got.Get("X-Api-Key") != "" || got.Get("Authorization") != "" || got.Get("X-Trace") != "plain" {
		t.Errorf("another host sent the credentials to a path it chose: %v", got)
	}

	// https -> http -> https: whoever sits on the plain hop picks the last URL.
	c := withSafeRedirects(&module.Env{Vars: v, HTTPClient: &http.Client{}}, true)
	hop := func(u string) *http.Request { r, _ := http.NewRequest(http.MethodGet, u, nil); return r }
	last := hop("https://api.example.com/c")
	last.Header.Set("X-Api-Key", "secret-key-123")
	if err := c.CheckRedirect(last, []*http.Request{hop("https://api.example.com/a"), hop("http://api.example.com/b")}); err != nil {
		t.Fatal(err)
	}
	if last.Header.Get("X-Api-Key") != "" {
		t.Error("the key came back after a plain HTTP hop")
	}
}

func TestDerivedSecretHeadersDoNotFollowRedirects(t *testing.T) {
	var got http.Header
	other := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() })
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other, http.StatusFound) })
	for _, expr := range []string{
		`printf \"bob:%s\" .vars.key | base64`, `printf \"bob:%s\" .vars.key | base64url`,
		".vars.key | sha256", ".vars.key | sha512", ".vars.key | trim | lower", ".vars.key | trim | upper", ".vars.key | trim",
	} {
		out := journey(t, " Secret-key-123 ", `{name: s, http: {url: "`+origin+`", headers: {X-Auth: "{{ `+expr+` }}", X-Trace: plain}}}`)
		if !strings.Contains(out, "s ok") || got.Get("X-Trace") != "plain" {
			t.Fatalf("%s: %s, headers %v", expr, out, got)
		}
		if got.Get("X-Auth") != "" {
			t.Errorf("{{ %s }} was sent to another host: %s", expr, got.Get("X-Auth"))
		}
	}
}

func TestSessionCookieNotSentOnDowngrade(t *testing.T) {
	var got []string
	plain := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = append(got, r.Header.Get("Cookie")) })
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "session", Path: "/"})
			return
		}
		http.Redirect(w, r, plain, http.StatusFound)
	}))
	defer secure.Close()
	client := secure.Client()
	client.Jar, _ = cookiejar.New(nil)
	for _, u := range []string{secure.URL + "/login", secure.URL + "/away", plain} {
		if res := run(t, client, config(t, "url: "+u)); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	if len(got) != 2 || got[0] != "" {
		t.Errorf("cookies of the HTTPS session sent in clear after a redirect: %q", got)
	}
	if got[1] != "sid=session" {
		t.Errorf("a request the config makes itself must keep the jar: %q", got)
	}
}

func TestAssertionRenderedEmptyFails(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/meta" {
			_, _ = io.WriteString(w, `{"sha256":""}`)
			return
		}
		w.Header().Set("X-V", "1")
		_, _ = io.WriteString(w, "corrupted")
	})
	meta := `{name: meta, http: {url: "` + url + `/meta", capture: {sum: {jsonpath: $.sha256}}}}`
	for _, assert := range []string{
		`sha256: "{{ .vars.sum }}"`, `sha256_header: "{{ .vars.sum }}"`, `contains: "{{ .vars.sum }}"`, `matches: "{{ .vars.sum }}"`,
		`headers: {X-V: {contains: "{{ .vars.sum }}"}}`, `headers: {X-V: {matches: "{{ .vars.sum }}"}}`,
		`on_status: {200: {contains: "{{ .vars.sum }}"}}`, `on_status: {200: {matches: "{{ .vars.sum }}"}}`,
	} {
		out := journey(t, "unused", meta, `{name: file, http: {url: "`+url+`/file", assert: {`+assert+`}}}`)
		if !strings.Contains(out, "file failed") {
			t.Errorf("%s: an empty value turned the check off: %s", assert, out)
		}
	}
}

func TestAllowedHostsWithNonASCIIHost(t *testing.T) {
	var dialed string
	client := &http.Client{Transport: &http.Transport{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, io.ErrUnexpectedEOF
	}}}
	// U+0130 lowercases to "i" in Go, but IDNA maps it to another domain.
	res := Module{}.Run(context.Background(), config(t, "url: \"http://g\u0130thub.com/\""), &module.Env{HTTPClient: client, AllowedHosts: []string{"github.com"}})
	if dialed != "" || res.Err == nil {
		t.Errorf("allowed_hosts [github.com] let the step dial %q (err %v)", dialed, res.Err)
	}
}

func TestNumericJSONPathFilter(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"id":9007199254740993,"n":5},{"id":2,"n":50,"price":1.50},{"id":18446744073709551615,"n":10.50}]`)
	})
	res := run(t, nil, config(t, "url: "+url+`
capture:
  gt: {jsonpath: "$[?(@.n > 10)].id", all: true}
  eq: {jsonpath: "$[?(@.n == 5)].id", all: true}
  text: {jsonpath: "$[?(@.id == 2)].price"}
  object: {jsonpath: "$[?(@.n >= 50)]"}
  plain: {jsonpath: "$[2].n"}
`))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	for name, want := range map[string]string{
		"gt": "[2 18446744073709551615]", "eq": "[9007199254740993]", "text": "1.50", "object": "map[id:2 n:50 price:1.50]", "plain": "10.50",
	} {
		if got := fmt.Sprint(res.Captured[name].Raw); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
}

func TestJSONPathAssertComparesNumbersByValue(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"whole":5.0,"price":10.50,"list":[1e2],"id":9007199254740993}`)
	})
	if res := run(t, nil, config(t, "url: "+url+"\nassert: {jsonpath: {$.whole: 5, $.price: 10.5, $.list: [100], $.id: 9007199254740993}}")); res.Err != nil {
		t.Error(res.Err)
	}
	for _, wrong := range []string{"$.whole: 5.1", "$.price: 10", "$.id: 9007199254740992"} {
		if res := run(t, nil, config(t, "url: "+url+"\nassert: {jsonpath: {"+wrong+"}}")); res.Err == nil {
			t.Errorf("%s accepted", wrong)
		}
	}
}

func TestDeeplyNestedJSONRejected(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(`{"a":`, 9000)+"1"+strings.Repeat("}", 9000)) // 54 kB
	})
	start := time.Now()
	res := run(t, nil, config(t, "url: "+url+"\nassert: {jsonpath: {$..a..b: 1}}"))
	if took := time.Since(start); res.Err == nil || took > time.Second {
		t.Errorf("a 54 kB response kept the step busy for %s (err %.80v)", took, res.Err)
	}
}

func TestUnknownMultipartFieldRejected(t *testing.T) {
	for field, src := range map[string]string{
		"filenam": `{body: {multipart: {f: {value: x, filenam: a.txt}}}}`,
		"sizes":   `{body: {multipart: {f: {payload: {kind: zip, size: 1KiB, sizes: 5MiB}}}}}`,
	} {
		if err := module.Decode(yamlNode(t, src), &Config{}); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("a typo in a multipart part passed validation: %s, err = %v", src, err)
		}
	}
	src := `{body: {multipart: {a: &a {filename: a.txt, payload: &p {kind: zip, size: 1KiB}}, b: {<<: *a, payload: *p}}}}`
	if err := module.Decode(yamlNode(t, src), &Config{}); err != nil {
		t.Errorf("aliases and merge keys rejected: %v", err)
	}
}

func TestAnchorSharedBetweenSteps(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-A") != "b" {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	out := journey(t, "unused", `{name: a, http: {url: "`+url+`", headers: &h {X-A: b}}}`, `{name: b, http: {url: "`+url+`", headers: *h }}`)
	if out != "a ok: \nb ok: " {
		t.Error(out)
	}
}

func yamlNode(t *testing.T, src string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Content[0]
}
