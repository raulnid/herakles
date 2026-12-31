// Package vars holds the per-cycle, per-target variable map shared by steps.
package vars

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// minSecretLen avoids masking half of every log line with a tiny secret.
const minSecretLen = 4

// Value is a variable value. Raw is whatever the source produced: a YAML
// scalar (string, int, float64, bool), a captured value or a map such as a
// payload's {sha256, size}.
type Value struct {
	Raw    any
	Secret bool
}

// Vars is not safe for concurrent use: the steps of a target run in sequence.
type Vars struct {
	raw     map[string]any
	secret  map[string]bool
	secrets map[string]bool // every secret scalar long enough to mask
}

func New() *Vars {
	return &Vars{raw: map[string]any{}, secret: map[string]bool{}, secrets: map[string]bool{}}
}

// With returns a masker for the secrets of v, which may be nil, and of extra.
func (v *Vars) With(extra ...any) *Vars {
	m := New()
	if v != nil {
		maps.Copy(m.secrets, v.secrets)
	}
	for _, x := range extra {
		m.addValue("", x)
	}
	return m
}

// Set stores a value; the last write wins.
func (v *Vars) Set(name string, val Value) {
	v.raw[name], v.secret[name] = val.Raw, val.Secret
	if val.Secret {
		v.addValue(name, val.Raw)
	}
}

// addValue walks nested slices and maps (such as captured JSON objects or
// foreach lists) so every secret scalar is masked individually.
func (v *Vars) addValue(name string, raw any) {
	switch x := raw.(type) {
	case nil:
		return
	case []any:
		for _, it := range x {
			v.addValue(name, it)
		}
	case map[string]any:
		for _, it := range x {
			v.addValue(name, it)
		}
	case map[any]any: // YAML with keys such as 404
		for _, it := range x {
			v.addValue(name, it)
		}
	default:
		s := fmt.Sprint(x)
		if len(s) < minSecretLen {
			if name != "" {
				slog.Warn("secret too short to be redacted from logs", "var", name)
			}
			return
		}
		v.secrets[s] = true
	}
}

// percentHex matches the escapes url.QueryEscape writes; other software writes them in lower case.
var percentHex = regexp.MustCompile(`%[0-9A-F]{2}`)

// forms lists how a secret can show up in an error or a header: as it is,
// changed by a template function (trim, lower, upper, sha256, base64...), or
// escaped by whoever quoted it (URLs, JSON, HTML, Go's %q).
func forms(s string) []string {
	var out []string
	add := func(fs ...string) {
		for _, f := range fs {
			if len(f) >= minSecretLen {
				out = append(out, f)
			}
		}
	}
	bases := []string{s}
	if t := strings.TrimSpace(s); t != s && len(t) >= minSecretLen { // the trim function, and HTTP trims header values
		bases = append(bases, t)
	}
	for _, s := range bases {
		h256, h512 := sha256.Sum256([]byte(s)), sha512.Sum512([]byte(s))
		add(s, strings.ToLower(s), strings.ToUpper(s), hex.EncodeToString(h256[:]), hex.EncodeToString(h512[:]))
		query, path := url.QueryEscape(s), url.PathEscape(s)
		add(query, path, (&url.URL{Path: s}).EscapedPath(),
			percentHex.ReplaceAllStringFunc(query, strings.ToLower), percentHex.ReplaceAllStringFunc(path, strings.ToLower))
		jHTML, _ := json.Marshal(s)
		quoted, ascii := strconv.Quote(s), strconv.QuoteToASCII(s)
		for _, q := range []string{string(jHTML[1 : len(jHTML)-1]), jsonUnescaped(s), quoted[1 : len(quoted)-1], ascii[1 : len(ascii)-1]} {
			add(q, strings.ReplaceAll(q, "/", `\/`)) // PHP escapes slashes in JSON
		}
		add(html.EscapeString(s))
		add(base64Forms(s)...)
	}
	return out
}

// base64Forms returns the characters that stand for s inside the base64 of any
// text that holds it, such as "user:" + s: they depend only on the offset of s
// modulo 3.
func base64Forms(s string) []string {
	var out []string
	for off := range 3 {
		first, last := (off*8+5)/6, (off+len(s))*8/6 // characters made of bits of s alone
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			e := enc.EncodeToString(append(make([]byte, off), s...))
			padding := strings.Repeat("=", (4-len(e)%4)%4)
			out = append(out, e[first:]+padding, e[first:], e[first:last])
		}
	}
	return out
}

func jsonUnescaped(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSuffix(buf.String(), "\n")
	if len(out) >= 2 {
		return out[1 : len(out)-1]
	}
	return s
}

func (v *Vars) Get(name string) (Value, bool) {
	raw, ok := v.raw[name]
	return Value{Raw: raw, Secret: v.secret[name]}, ok
}

// Data returns the raw values, as seen by templates under .vars. It is the
// live map, not a copy: callers must not modify it.
func (v *Vars) Data() map[string]any { return v.raw }

// Clone returns a copy that can learn more secrets without changing v.
func (v *Vars) Clone() *Vars {
	return &Vars{raw: maps.Clone(v.raw), secret: maps.Clone(v.secret), secrets: maps.Clone(v.secrets)}
}

// Redact masks every secret value found in s. Secrets that overlap are masked
// together, so none leaves a tail behind.
func (v *Vars) Redact(s string) string { return v.mask(s, false) }

// RedactCut is Redact for a text that was cut at its end, where it may hold
// only the beginning of a secret.
func (v *Vars) RedactCut(s string) string { return v.mask(s, true) }

// maxError bounds the text of an error: a server can put a megabyte into a
// value that an error quotes, and the text goes to the log and the report.
const maxError = 2048

// RedactError is Redact for the text of an error, which it also bounds. It cuts
// first, so the work does not depend on how long a text a server sends.
func (v *Vars) RedactError(s string) string {
	if len(s) <= maxError {
		return v.Redact(s)
	}
	return strings.ToValidUTF8(v.RedactCut(s[:maxError]), "") + "... (cut)"
}

func (v *Vars) mask(s string, cut bool) string {
	reach := make([]int, len(s)) // where the longest secret that starts here ends
	for sec := range v.secrets {
		for _, f := range forms(sec) {
			for from := 0; ; from++ {
				i := strings.Index(s[from:], f)
				if i < 0 {
					break
				}
				from += i
				reach[from] = max(reach[from], from+len(f))
			}
			for n := min(len(f)-1, len(s)); cut && n > 0; n-- {
				if strings.HasSuffix(s, f[:n]) {
					reach[len(s)-n] = len(s)
					break
				}
			}
		}
	}
	var b strings.Builder
	end := 0 // of what is masked so far
	for i, to := range reach {
		if to > 0 && (i > end || i == 0) {
			b.WriteString(s[end:i])
			b.WriteString("***")
		}
		end = max(end, to)
	}
	b.WriteString(s[end:])
	return b.String()
}
