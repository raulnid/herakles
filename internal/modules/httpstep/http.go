// Package httpstep is the http module: one HTTP request with captures,
// assertions, per-phase timings and transfer rates.
package httpstep

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	cfgfile "github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/vars"
)

func init() { module.Register("http", Module{}) }

type Config struct {
	Method          string             `yaml:"method"`
	URL             string             `yaml:"url"`
	FollowRedirects *bool              `yaml:"follow_redirects"` // default true; false returns 3xx responses directly
	Headers         map[string]string  `yaml:"headers"`
	Body            *Body              `yaml:"body"`
	Capture         map[string]Capture `yaml:"capture"`
	Assert          Assert             `yaml:"assert"`
}

// Capture stores one value of the response in a variable. Exactly one of
// JSONPath, Header or Status is set.
type Capture struct {
	JSONPath string `yaml:"jsonpath"`
	Header   string `yaml:"header"`
	Status   bool   `yaml:"status"`
	All      bool   `yaml:"all"` // jsonpath: every match as a list, maybe empty, for foreach
	Secret   bool   `yaml:"secret"`
}

type Assert struct {
	// Status lists accepted codes. Empty means any 2xx. Use it for expected
	// failures too: [401, 403] checks that a request is rejected.
	Status   Codes                   `yaml:"status"`
	Headers  map[string]HeaderAssert `yaml:"headers"`  // header name -> check
	JSONPath map[string]any          `yaml:"jsonpath"` // path -> expected value
	Contains module.NonEmpty         `yaml:"contains"` // substring required in response body (up to 1 MiB)
	Matches  module.NonEmpty         `yaml:"matches"`  // RE2 regexp required to match response body (up to 1 MiB)
	Size     *int64                  `yaml:"size"`     // response body length in bytes
	// The body's SHA-256 is checked against SHA256 (hex, usually the
	// {{ .vars.upload.sha256 }} of a payload or a captured value) and/or
	// against the digest the server sends in the SHA256Header response
	// header (hex, base64 or RFC 9530 Content-Digest).
	SHA256       module.NonEmpty `yaml:"sha256"`
	SHA256Header module.NonEmpty `yaml:"sha256_header"`
	// OnStatus adds checks for one accepted code only: with status [200, 404],
	// a 404 can be required to carry the API's "not found" message.
	OnStatus map[int]StatusAssert `yaml:"on_status"`
}

// Codes lists status codes. A templated one is unknown until run time and
// counts as 0.
type Codes []int

func (c *Codes) UnmarshalYAML(n *yaml.Node) error {
	err := n.Decode((*[]int)(c)) // leaves out what is not a number
	for _, code := range n.Content {
		if module.Templated(code.Value) {
			*c = append(*c, 0)
		}
	}
	return err
}

type StatusAssert struct {
	Headers  map[string]HeaderAssert `yaml:"headers"`
	JSONPath map[string]any          `yaml:"jsonpath"`
	Contains module.NonEmpty         `yaml:"contains"`
	Matches  module.NonEmpty         `yaml:"matches"`
}

// HeaderAssert checks one response header. In YAML it accepts either a plain
// string (exact match) or a mapping with equals, contains, matches, present
// or absent.
type HeaderAssert struct {
	Equals   *string         `yaml:"equals"`
	Contains module.NonEmpty `yaml:"contains"`
	Matches  module.NonEmpty `yaml:"matches"`
	Present  bool            `yaml:"present"`
	Absent   bool            `yaml:"absent"`
}

func (h *HeaderAssert) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		h.Equals = &s
		return nil
	}
	return cfgfile.DecodeFields(n, "header assert", map[string]any{
		"equals": &h.Equals, "contains": &h.Contains, "matches": &h.Matches, "present": &h.Present, "absent": &h.Absent,
	})
}

type Module struct{}

func (Module) NewConfig() any { return &Config{} }

func (Module) Outputs(cfg any) []string {
	c := cfg.(*Config)
	out := make([]string, 0, len(c.Capture))
	for name := range c.Capture {
		out = append(out, name)
	}
	return append(out, c.Body.outputNames()...)
}

func (Module) IsTransfer(cfg any) bool {
	c := cfg.(*Config)
	return c.downloads() || c.Body.uploads()
}

func (c *Config) downloads() bool { return c.hashes() || c.Assert.Size != nil }

func (c *Config) hashes() bool { return c.Assert.SHA256 != "" || c.Assert.SHA256Header != "" }

func (Module) Validate(cfg any) error {
	c := cfg.(*Config)
	var errs []error
	if !module.Templated(c.URL) {
		if err := validateURL(c.URL); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.Body.validate(); err != nil {
		errs = append(errs, err)
	}
	for name, cp := range c.Capture {
		n := 0
		for _, set := range []bool{cp.JSONPath != "", cp.Header != "", cp.Status} {
			if set {
				n++
			}
		}
		if n != 1 {
			errs = append(errs, fmt.Errorf("capture %q: exactly one of jsonpath, header or status is required", name))
		}
		if cp.All && cp.JSONPath == "" {
			errs = append(errs, fmt.Errorf("capture %q: all needs jsonpath", name))
		}
		if cp.JSONPath != "" && !module.Templated(cp.JSONPath) {
			if _, err := compile(cp.JSONPath); err != nil {
				errs = append(errs, fmt.Errorf("capture %q: jsonpath: %w", name, err))
			}
		}
	}
	if s := string(c.Assert.SHA256); s != "" && !module.Templated(s) {
		if b, err := hex.DecodeString(s); err != nil || len(b) != sha256.Size {
			errs = append(errs, fmt.Errorf("assert sha256 %q: want 64 hex characters", s))
		}
	}
	if s := c.Assert.Size; s != nil && *s < 0 {
		errs = append(errs, fmt.Errorf("assert size %d: must not be negative", *s))
	}
	errs = append(errs, validateHeaders("assert", c.Assert.Headers)...)
	errs = append(errs, validatePaths("assert", c.Assert.JSONPath)...)
	if c.Assert.Matches != "" && !module.Templated(string(c.Assert.Matches)) {
		if _, err := compileRegex(string(c.Assert.Matches)); err != nil {
			errs = append(errs, fmt.Errorf("assert matches %q: %w", c.Assert.Matches, err))
		}
	}
	for code, sa := range c.Assert.OnStatus {
		if !slices.Contains(c.Assert.Status, code) && !slices.Contains(c.Assert.Status, 0) && (len(c.Assert.Status) > 0 || code/100 != 2) {
			errs = append(errs, fmt.Errorf("assert on_status %d: not an accepted status", code))
		}
		where := fmt.Sprintf("assert on_status %d", code)
		errs = append(errs, validateHeaders(where, sa.Headers)...)
		errs = append(errs, validatePaths(where, sa.JSONPath)...)
		if sa.Matches != "" && !module.Templated(string(sa.Matches)) {
			if _, err := compileRegex(string(sa.Matches)); err != nil {
				errs = append(errs, fmt.Errorf("%s matches %q: %w", where, sa.Matches, err))
			}
		}
	}
	for _, s := range c.Assert.Status {
		if s != 0 && (s < 100 || s > 599) { // 0: templated, unknown until run time
			errs = append(errs, fmt.Errorf("assert status %d: not an HTTP status code", s))
		}
	}
	return errors.Join(errs...)
}

func validateHeaders(where string, m map[string]HeaderAssert) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(m)) {
		ha := m[name]
		hasMatch := ha.Equals != nil || ha.Contains != "" || ha.Matches != "" || ha.Present
		if !hasMatch && !ha.Absent {
			errs = append(errs, fmt.Errorf("%s header %q: set one of equals, contains, matches, present or absent", where, name))
			continue
		}
		if ha.Absent && hasMatch {
			errs = append(errs, fmt.Errorf("%s header %q: absent cannot be combined with other checks", where, name))
		}
		if ha.Matches != "" && !module.Templated(string(ha.Matches)) {
			if _, err := compileRegex(string(ha.Matches)); err != nil {
				errs = append(errs, fmt.Errorf("%s header %q matches %q: %w", where, name, ha.Matches, err))
			}
		}
	}
	return errs
}

func validatePaths(where string, m map[string]any) []error {
	var errs []error
	for path := range m {
		if module.Templated(path) {
			continue
		}
		if _, err := compile(path); err != nil {
			errs = append(errs, fmt.Errorf("%s jsonpath %q: %w", where, path, err))
		}
	}
	return errs
}

// Run does not repeat Validate: the config was checked at startup, and a bad
// templated value fails where it is used.
func (Module) Run(ctx context.Context, cfg any, env *module.Env) module.Result {
	c := cfg.(*Config)
	body, err := c.Body.build()
	if err != nil {
		return module.Result{Err: err}
	}
	defer func() { _ = body.Close() }()
	var reqBody io.Reader
	if body.r != nil {
		reqBody = body
	}
	tr := &tracer{}
	method := cmp.Or(strings.ToUpper(c.Method), http.MethodGet)
	if err := validateURL(c.URL); err != nil {
		return module.Result{Err: err}
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, tr.clientTrace()), method, c.URL, reqBody)
	if err != nil {
		return module.Result{Err: err}
	}
	if err := env.CheckHost(req.URL.Hostname()); err != nil {
		return module.Result{Err: err}
	}
	req.ContentLength = body.length
	req.Header.Set("User-Agent", env.UserAgent)
	if env.TraceParent != "" {
		req.Header.Set("Traceparent", env.TraceParent) // a traceparent in headers overrides it below
	}
	if body.ctype != "" {
		req.Header.Set("Content-Type", body.ctype)
	}
	for k, v := range c.Headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v // net/http ignores it among the headers
		}
		req.Header.Set(k, v)
	}

	basicSecrets := derivedBasicSecrets(req.Header, env.Vars)
	tr.begin()
	follow := c.FollowRedirects == nil || *c.FollowRedirects
	resp, err := withSafeRedirects(env, follow).Do(req)
	if err != nil {
		return module.Result{Err: masked(err, env.Vars.With(basicSecrets...)), Phases: tr.phases(time.Now())}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// The body is the raw connection, which ctx no longer closes: reading it can block forever.
		_ = resp.Body.Close()
		resp.Body = http.NoBody
	}
	var expectedSize int64
	if c.Assert.Size != nil {
		expectedSize = *c.Assert.Size
	}
	rb, readErr := readBody(resp.Body, resp.ContentLength, c.needsBody(), c.hashes(), c.downloads(), expectedSize)
	// The response may hold secrets this step was about to set: an error about it must not show them.
	rb.mask = sync.OnceValue(func() *vars.Vars {
		return env.Vars.With(append(basicSecrets, c.freshSecrets(resp, rb)...)...)
	})
	res := module.Result{Phases: tr.phases(time.Now()), Cert: module.FirstToExpire(resp.TLS)}
	if body.uploads {
		n, firstRead := body.stats()
		res.Transfers = append(res.Transfers, module.Transfer{Direction: "upload", Bytes: n, Duration: tr.uploadTime(firstRead)})
	}
	if c.downloads() {
		res.Transfers = append(res.Transfers, module.Transfer{Direction: "download", Bytes: rb.size, Duration: res.Phases["transfer"]})
	}
	if readErr != nil {
		res.Err = masked(fmt.Errorf("reading response body: %w", readErr), rb.mask())
		return res
	}
	if res.Captured, res.Err = c.check(resp, rb); res.Err != nil {
		res.Err = masked(res.Err, rb.mask())
		if resp.StatusCode/100 == 2 && c.accepts(resp.StatusCode) { // the server did it: cleanup needs the id
			res.Captured = c.available(resp, rb)
		}
		return res
	}
	outs, err := body.outputs()
	if err != nil {
		res.Err = masked(err, rb.mask())
		return res
	}
	maps.Copy(res.Captured, outs)
	return res
}

// needsBody reports whether the body prefix (up to 1 MiB) must be retained
// for JSONPath or text/regex assertions.
func (c *Config) needsBody() bool {
	if len(c.Assert.JSONPath) > 0 || c.Assert.Contains != "" || c.Assert.Matches != "" || c.capturesJSON() {
		return true
	}
	for _, sa := range c.Assert.OnStatus {
		if len(sa.JSONPath) > 0 || sa.Contains != "" || sa.Matches != "" {
			return true
		}
	}
	return false
}

func (c *Config) capturesJSON() bool {
	for _, cp := range c.Capture {
		if cp.JSONPath != "" {
			return true
		}
	}
	return false
}

func (c *Config) accepts(status int) bool {
	if len(c.Assert.Status) == 0 {
		return status/100 == 2
	}
	return slices.Contains(c.Assert.Status, status)
}

// check applies assertions in order and then captures.
func (c *Config) check(resp *http.Response, rb *respBody) (map[string]vars.Value, error) {
	if !c.accepts(resp.StatusCode) {
		want := "2xx"
		if len(c.Assert.Status) > 0 {
			want = fmt.Sprint(c.Assert.Status)
		}
		return nil, fmt.Errorf("status %d, want %s%s", resp.StatusCode, want, rb.excerpt())
	}
	if c.Assert.Size != nil && rb.size != *c.Assert.Size {
		return nil, fmt.Errorf("body size %d bytes, want %d", rb.size, *c.Assert.Size)
	}
	if c.Assert.SHA256 != "" && !strings.EqualFold(rb.sha256, string(c.Assert.SHA256)) {
		return nil, fmt.Errorf("body sha256 %s, want %s", rb.sha256, strings.ToLower(string(c.Assert.SHA256)))
	}
	if h := string(c.Assert.SHA256Header); h != "" {
		err := fmt.Errorf("header %s not in response", h)
		var want string
		for _, v := range resp.Header.Values(h) { // a list header may be split over several lines
			if want, err = parseDigest(v); err == nil {
				break
			}
		}
		if err != nil {
			return nil, fmt.Errorf("assert sha256_header %s: %w", h, err)
		}
		if rb.sha256 != want {
			return nil, fmt.Errorf("body sha256 %s, but header %s says %s", rb.sha256, h, want)
		}
	}

	onStatus := c.Assert.OnStatus[resp.StatusCode]
	for _, hdrs := range []map[string]HeaderAssert{c.Assert.Headers, onStatus.Headers} {
		if err := checkHeaders(resp.Header, hdrs); err != nil {
			return nil, err
		}
	}
	for _, check := range []struct{ contains, matches string }{
		{string(c.Assert.Contains), string(c.Assert.Matches)},
		{string(onStatus.Contains), string(onStatus.Matches)},
	} {
		if check.contains == "" && check.matches == "" {
			continue
		}
		text, err := rb.text()
		if err != nil {
			return nil, err
		}
		if check.contains != "" && !bytes.Contains(text, []byte(check.contains)) {
			return nil, fmt.Errorf("assert body does not contain %q%s", check.contains, rb.excerpt())
		}
		if check.matches != "" {
			re, err := compileRegex(check.matches)
			if err != nil {
				return nil, fmt.Errorf("assert matches %q: %w", check.matches, err)
			}
			if !re.Match(text) {
				return nil, fmt.Errorf("assert body does not match %q%s", check.matches, rb.excerpt())
			}
		}
	}

	var doc *document
	if len(c.Assert.JSONPath) > 0 || len(onStatus.JSONPath) > 0 || c.capturesJSON() {
		var err error
		if doc, err = rb.json(); err != nil {
			return nil, fmt.Errorf("%w%s", err, rb.excerpt())
		}
	}
	for _, want := range []map[string]any{c.Assert.JSONPath, onStatus.JSONPath} {
		for _, path := range slices.Sorted(maps.Keys(want)) {
			got, err := first(doc, path)
			if err != nil {
				return nil, fmt.Errorf("assert %w%s", err, rb.excerpt())
			}
			if !jsonEqual(got, want[path]) {
				return nil, fmt.Errorf("assert jsonpath %s = %s, want %s%s", path, jsonString(got), jsonString(want[path]), rb.excerpt())
			}
		}
	}

	captured := map[string]vars.Value{}
	for _, name := range slices.Sorted(maps.Keys(c.Capture)) {
		cp := c.Capture[name]
		raw, err := cp.value(resp, doc)
		if err != nil {
			if cp.JSONPath != "" {
				err = fmt.Errorf("%w%s", err, rb.excerpt())
			}
			return nil, fmt.Errorf("capture %q: %w", name, err)
		}
		captured[name] = vars.Value{Raw: raw, Secret: cp.Secret}
	}
	return captured, nil
}

// freshSecrets returns every value of the response that a secret capture points
// at. If the body looks like JSON but does not parse, they cannot be told from
// the rest, so its excerpt is withheld.
func (c *Config) freshSecrets(resp *http.Response, rb *respBody) []any {
	var out []any
	for _, cp := range c.Capture {
		switch {
		case !cp.Secret:
		case cp.Header != "":
			for _, v := range resp.Header.Values(cp.Header) {
				out = append(out, v)
			}
		case cp.JSONPath != "":
			doc, err := rb.json()
			if err != nil {
				head := bytes.TrimSpace(rb.head)
				rb.withheld = len(head) > 0 && strings.ContainsRune(`{["`, rune(head[0]))
				continue
			}
			if x, err := compile(cp.JSONPath); err == nil {
				out = append(out, doc.get(x)...)
			}
		}
	}
	return out
}

func (cp Capture) value(resp *http.Response, doc *document) (any, error) {
	switch {
	case cp.Status:
		return resp.StatusCode, nil
	case cp.Header != "":
		v := resp.Header.Get(cp.Header)
		if v == "" {
			return nil, fmt.Errorf("header %s not in response", cp.Header)
		}
		return v, nil
	case cp.All:
		x, err := compile(cp.JSONPath)
		if err != nil {
			return nil, fmt.Errorf("jsonpath %s: %w", cp.JSONPath, err)
		}
		return doc.get(x), nil // never nil: no match is an empty list
	}
	return first(doc, cp.JSONPath)
}

// available returns the captures the response has, whatever else is wrong with it.
func (c *Config) available(resp *http.Response, rb *respBody) map[string]vars.Value {
	doc, err := rb.json()
	out := map[string]vars.Value{}
	for name, cp := range c.Capture {
		if cp.JSONPath != "" && err != nil {
			continue
		}
		if raw, err := cp.value(resp, doc); err == nil {
			out[name] = vars.Value{Raw: raw, Secret: cp.Secret}
		}
	}
	return out
}

func checkHeaders(h http.Header, want map[string]HeaderAssert) error {
	for _, name := range slices.Sorted(maps.Keys(want)) {
		ha := want[name]
		vals := h.Values(name)
		if ha.Absent {
			if len(vals) > 0 {
				return fmt.Errorf("assert header %s = %q, want absent", name, vals[0])
			}
			continue
		}
		if len(vals) == 0 {
			return fmt.Errorf("assert header %s not in response", name)
		}
		if ha.Equals != nil && !slices.Contains(vals, *ha.Equals) {
			return fmt.Errorf("assert header %s = %q, want %q", name, vals[0], *ha.Equals)
		}
		if ha.Contains != "" && !slices.ContainsFunc(vals, func(v string) bool { return strings.Contains(v, string(ha.Contains)) }) {
			return fmt.Errorf("assert header %s = %q, does not contain %q", name, vals[0], ha.Contains)
		}
		if ha.Matches != "" {
			re, err := compileRegex(string(ha.Matches))
			if err != nil {
				return fmt.Errorf("assert header %s matches %q: %w", name, ha.Matches, err)
			}
			if !slices.ContainsFunc(vals, re.MatchString) {
				return fmt.Errorf("assert header %s = %q, does not match %q", name, vals[0], ha.Matches)
			}
		}
	}
	return nil
}

// withSafeRedirects shares the cycle's transport and cookies but guards
// against credential leaks and redirect SSRF:
//   - when follow is false, returns the 3xx response without following;
//   - only http and https schemes are followed;
//   - from a redirect to another host or an HTTPS-to-HTTP downgrade on,
//     auth/cookie/referer headers and any header carrying a tracked secret
//     are stripped;
//   - cross-host redirects to loopback, unspecified, or link-local (IMDS)
//     addresses are blocked unless the origin itself targeted one.
func withSafeRedirects(env *module.Env, follow bool) *http.Client {
	c := *env.HTTPClient
	jar := &downgradeJar{CookieJar: c.Jar}
	if c.Jar != nil {
		c.Jar = jar
	}
	if !follow {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &c
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to unsupported scheme %q blocked", req.URL.Scheme)
		}
		if err := env.CheckHost(req.URL.Hostname()); err != nil {
			return fmt.Errorf("redirect blocked: %w", err)
		}
		sameHost := strings.EqualFold(req.URL.Host, via[0].URL.Host)
		// Go sends the step's headers again on every hop, so one hop outside the
		// origin or in clear counts for the rest of the chain: whoever answered
		// it chose this URL.
		exposed, secure := false, false
		for _, hop := range append(slices.Clone(via), req) {
			secure = secure || hop.URL.Scheme == "https"
			exposed = exposed || !strings.EqualFold(hop.URL.Host, via[0].URL.Host) || (secure && hop.URL.Scheme != "https")
		}
		jar.withhold = secure && req.URL.Scheme != "https"
		if !sameHost {
			policy := module.RedirectPolicy{
				URL:            req.URL,
				AllowLoopback:  module.IsLoopbackHost(via[0].URL.Hostname()),
				AllowLinkLocal: module.IsLinkLocalHost(via[0].URL.Hostname()),
			}
			if err := checkRedirectHost(req.URL.Hostname(), policy); err != nil {
				return err
			}
			// Propagate policy into the request context so the transport's
			// DialContext also enforces it after DNS resolution.
			*req = *req.WithContext(module.WithRedirectPolicy(req.Context(), policy))
		}
		if exposed {
			for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Referer"} {
				req.Header.Del(h)
			}
			if env.Vars != nil {
				for k, vs := range req.Header {
					for _, v := range vs {
						if env.Vars.Redact(v) != v {
							req.Header.Del(k)
							break
						}
					}
				}
			}
		}
		return nil
	}
	return &c
}

// downgradeJar keeps the cookies of an HTTPS session off a plain HTTP hop. The
// client adds them after CheckRedirect, and only Secure cookies stay behind.
type downgradeJar struct {
	http.CookieJar
	withhold bool
}

func (j *downgradeJar) Cookies(u *url.URL) []*http.Cookie {
	if j.withhold {
		return nil
	}
	return j.CookieJar.Cookies(u)
}

func validateURL(raw string) error {
	if raw == "" {
		return errors.New("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Without the part that url.Parse rejects and quotes: it may be a piece of a secret, which no one can recognize.
		reason, _, _ := strings.Cut(errors.Unwrap(err).Error(), `"`)
		return fmt.Errorf("url %q: %s", raw, strings.TrimSpace(reason))
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("url %q: want http or https URL with host", raw)
	}
	return nil
}

func checkRedirectHost(host string, p module.RedirectPolicy) error {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if (h == "localhost" || strings.HasSuffix(h, ".localhost")) && !p.AllowLoopback {
		return fmt.Errorf("redirect to loopback host %q blocked", host)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return module.CheckRedirectAddr(addr, p)
	}
	return nil
}

// derivedBasicSecrets collects Base64 tokens sent in Basic auth headers whose
// decoded payload contains a tracked secret (e.g. "user:secret", whose base64
// differs from base64(secret) due to alignment).
func derivedBasicSecrets(h http.Header, v *vars.Vars) []any {
	if v == nil {
		v = vars.New()
	}
	var out []any
	for _, name := range []string{"Authorization", "Proxy-Authorization"} {
		for _, val := range h.Values(name) {
			fields := strings.Fields(val)
			if len(fields) != 2 || !strings.EqualFold(fields[0], "basic") {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(fields[1])
			if err != nil {
				continue
			}
			if decoded := string(raw); v.Redact(decoded) != decoded {
				out = append(out, fields[1])
			}
		}
	}
	return out
}

func masked(err error, mask *vars.Vars) error {
	if s := mask.RedactError(err.Error()); s != err.Error() {
		return errors.New(s)
	}
	return err
}
