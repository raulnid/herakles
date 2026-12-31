package httpstep

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/ohler55/ojg/jp"
	"github.com/raulnid/herakles/internal/modules/payload"
	"github.com/raulnid/herakles/internal/vars"
)

const (
	excerptLen = 200
	// shortcut: JSON captures and asserts parse at most 1 MiB, raise it if an API returns bigger documents.
	maxJSON = 1 << 20
	// maxDepth bounds JSON nesting: a path such as $..a..b takes time quadratic in it, which no timeout interrupts.
	maxDepth = 100
	// maxDrain bounds response draining when the step neither parses JSON nor measures/hashes the body,
	// so a misbehaving server cannot stream unbounded bytes while still allowing keep-alive reuse.
	maxDrain = 1 << 20
)

var readBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32<<10)
		return &b
	},
}

// respBody is the response read in one streaming pass: hashed and counted
// whole when requested, with only a bounded prefix kept in memory.
type respBody struct {
	sha256 string
	size   int64
	head   []byte
	mask   func() *vars.Vars // hides secrets in errors about the body
	// withheld is set by mask: the body may hold a secret that could not be located.
	withheld bool
}

// readBody hashes only when asked: sha256 of a large download costs CPU for nothing.
// Reads are always bounded so an untrusted server or decompression bomb cannot
// stream unbounded data into memory or CPU.
// length is the announced Content-Length, or -1: it only sizes the prefix buffer.
func readBody(r io.Reader, length int64, keepJSON, hash, measure bool, expectedSize int64) (*respBody, error) {
	keep := excerptLen
	if keepJSON {
		keep = maxJSON + 1
	}
	p := &prefix{max: keep, b: make([]byte, 0, min(max(length, 0), int64(keep)))}
	var w io.Writer = p
	var sumFn func() string
	if hash {
		hasher := sha256.New()
		sumFn = func() string { return hex.EncodeToString(hasher.Sum(nil)) }
		w = io.MultiWriter(hasher, p)
	}
	var limit int64
	switch {
	case measure:
		limit = max(int64(payload.MaxSize), expectedSize) + 1
	case keepJSON:
		limit = maxJSON + 1
	default:
		limit = maxDrain
	}
	r = io.LimitReader(r, limit)

	bufp := readBufPool.Get().(*[]byte)
	n, err := io.CopyBuffer(w, r, *bufp)
	readBufPool.Put(bufp)

	rb := &respBody{size: n, head: p.b}
	if sumFn != nil {
		rb.sha256 = sumFn()
	}
	if err == nil && measure && n >= limit {
		return rb, fmt.Errorf("response body exceeds %d byte transfer limit", limit-1)
	}
	return rb, err
}

func (rb *respBody) json() (any, error) {
	if len(rb.head) > maxJSON {
		return nil, fmt.Errorf("response body over %d bytes, too large for jsonpath", maxJSON)
	}
	// UseNumber keeps large integer ids exact; jp walks the generic result.
	dec := json.NewDecoder(bytes.NewReader(rb.head))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("response is not JSON: %w", err)
	}
	if dec.More() {
		return nil, errors.New("response is not JSON: data after the first value")
	}
	if deeperThan(maxDepth, doc) {
		return nil, fmt.Errorf("response nests JSON deeper than %d levels", maxDepth)
	}
	return doc, nil
}

func deeperThan(levels int, v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for _, c := range v {
			if levels == 0 || deeperThan(levels-1, c) {
				return true
			}
		}
	case []any:
		for _, c := range v {
			if levels == 0 || deeperThan(levels-1, c) {
				return true
			}
		}
	}
	return false
}

func (rb *respBody) text() ([]byte, error) {
	if len(rb.head) > maxJSON {
		return nil, fmt.Errorf("response body over %d bytes, too large for text assertion", maxJSON)
	}
	return rb.head, nil
}

// excerpt is the first bytes of the body for error messages, on one line.
func (rb *respBody) excerpt() string {
	b := string(rb.head[:min(len(rb.head), excerptLen)])
	if b == "" {
		return ""
	}
	// Masked before anything else changes the text: the core cannot recognize a
	// secret that was cut or lost its line breaks.
	mask := rb.mask()
	switch {
	case rb.withheld:
		return "; body withheld: malformed JSON that may hold a secret capture"
	case rb.size > excerptLen:
		b = mask.RedactCut(b)
	default:
		b = mask.Redact(b)
	}
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, b)
	return "; body: " + strings.TrimSpace(strings.ToValidUTF8(s, "?"))
}

type prefix struct {
	max int
	b   []byte
}

func (p *prefix) Write(b []byte) (int, error) {
	if room := p.max - len(p.b); room > 0 {
		p.b = append(p.b, b[:min(room, len(b))]...)
	}
	return len(b), nil
}

// maxCachedPaths bounds compiled JSONPath and regexp caches so templated
// expressions (which vary per cycle or per item) cannot grow memory unbounded.
const maxCachedPaths = 1024

var (
	pathsMu sync.RWMutex
	paths   = map[string]jp.Expr{}

	regexMu sync.RWMutex
	regexes = map[string]*regexp.Regexp{}
)

func compileRegex(expr string) (*regexp.Regexp, error) {
	regexMu.RLock()
	re, ok := regexes[expr]
	regexMu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	regexMu.Lock()
	if len(regexes) >= maxCachedPaths {
		clear(regexes)
	}
	regexes[expr] = re
	regexMu.Unlock()
	return re, nil
}

func compile(path string) (jp.Expr, error) {
	pathsMu.RLock()
	x, ok := paths[path]
	pathsMu.RUnlock()
	if ok {
		return x, nil
	}
	x, err := jp.ParseString(path)
	if err != nil {
		return nil, err
	}
	pathsMu.Lock()
	if len(paths) >= maxCachedPaths {
		clear(paths)
	}
	paths[path] = x
	pathsMu.Unlock()
	return x, nil
}

func first(doc any, path string) (any, error) {
	x, err := compile(path)
	if err != nil {
		return nil, fmt.Errorf("jsonpath %s: %w", path, err)
	}
	got := get(x, path, doc)
	if len(got) == 0 {
		return nil, errors.New("jsonpath " + path + " matched nothing")
	}
	return got[0], nil
}

// get evaluates a path. A filter like [?(@.n > 10)] skips a json.Number, so it
// runs on a copy with Go numbers, and what it finds gets its exact text back.
func get(x jp.Expr, path string, doc any) []any {
	if !strings.Contains(path, "?") {
		return x.Get(doc)
	}
	texts := map[any]any{}
	got := x.Get(mapScalars(doc, func(v any) any {
		num := goNumber(v)
		if num != v {
			texts[num] = v
		}
		return num
	}))
	return mapScalars(got, func(v any) any {
		if n, ok := texts[v]; ok {
			return n
		}
		return v
	}).([]any)
}

// goNumber turns a json.Number into an int64 or a float64. An integer over 64
// bits stays as it is: a float could turn an id into another one.
func goNumber(v any) any {
	n, ok := v.(json.Number)
	if !ok {
		return v
	}
	if i, err := n.Int64(); err == nil {
		return i
	}
	if f, err := n.Float64(); err == nil && strings.ContainsAny(string(n), ".eE") {
		return f
	}
	return v
}

func mapScalars(v any, f func(any) any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, c := range v {
			out[k] = mapScalars(c, f)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, c := range v {
			out[i] = mapScalars(c, f)
		}
		return out
	}
	return f(v)
}

// jsonEqual compares through JSON so 5, int64(5) and 5.0 are equal.
func jsonEqual(a, b any) bool {
	return jsonString(mapScalars(a, goNumber)) == jsonString(mapScalars(b, goNumber))
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// parseDigest reads a SHA-256 digest sent by the server: plain hex, plain
// base64 (as in x-amz-checksum-sha256), or the sha-256 member of an RFC 9530
// Content-Digest / Repr-Digest or an RFC 3230 Digest header. It returns hex.
func parseDigest(v string) (string, error) {
	for _, member := range strings.Split(v, ",") {
		if k, val, ok := strings.Cut(strings.TrimSpace(member), "="); ok && strings.EqualFold(k, "sha-256") {
			v = strings.Trim(val, ":")
			break
		}
	}
	v = strings.TrimSpace(v)
	if b, err := hex.DecodeString(v); err == nil && len(b) == sha256.Size {
		return strings.ToLower(v), nil
	}
	if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == sha256.Size {
		return hex.EncodeToString(b), nil
	}
	return "", fmt.Errorf("not a SHA-256 digest: %q", v)
}
