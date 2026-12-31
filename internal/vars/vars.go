// Package vars holds the per-cycle, per-target variable map shared by steps.
package vars

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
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
	secrets []string
	redact  *strings.Replacer
}

func New() *Vars { return &Vars{raw: map[string]any{}, secret: map[string]bool{}} }

// Set stores a value; the last write wins.
func (v *Vars) Set(name string, val Value) {
	v.raw[name], v.secret[name] = val.Raw, val.Secret
	if !val.Secret {
		return
	}
	before := len(v.secrets)
	v.addValue(name, val.Raw)
	if len(v.secrets) == before {
		return
	}
	// Longest first, so a secret that contains another is masked whole.
	slices.SortFunc(v.secrets, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(v.secrets))
	for _, sec := range v.secrets {
		pairs = append(pairs, sec, "***")
	}
	v.redact = strings.NewReplacer(pairs...)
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
		for _, k := range slices.Sorted(maps.Keys(x)) {
			v.addValue(name, x[k])
		}
	default:
		v.addSecret(name, fmt.Sprint(x))
	}
}

func (v *Vars) addSecret(name, s string) {
	if len(s) < minSecretLen {
		slog.Warn("secret too short to be redacted from logs", "var", name)
		return
	}
	// Errors quote URLs, JSON bodies (escaped with or without HTML escaping)
	// and base64-encoded headers, so mask each encoded form too.
	jHTML, _ := json.Marshal(s)
	forms := []string{
		s,
		url.QueryEscape(s),
		url.PathEscape(s),
		string(jHTML[1 : len(jHTML)-1]),
		jsonUnescaped(s),
		base64.StdEncoding.EncodeToString([]byte(s)),
		base64.RawStdEncoding.EncodeToString([]byte(s)),
		base64.URLEncoding.EncodeToString([]byte(s)),
		base64.RawURLEncoding.EncodeToString([]byte(s)),
	}
	for _, form := range forms {
		if len(form) >= minSecretLen && !slices.Contains(v.secrets, form) {
			v.secrets = append(v.secrets, form)
		}
	}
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

// Redact masks every secret value found in s.
func (v *Vars) Redact(s string) string {
	if v.redact == nil {
		return s
	}
	return v.redact.Replace(s)
}
