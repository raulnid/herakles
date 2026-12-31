package vars

import (
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/raulnid/herakles/internal/config"
)

func secret(raw any) *Vars {
	v := New()
	v.Set("s", Value{Raw: raw, Secret: true})
	return v
}

// YAML gives a map with a key such as 404 another Go type.
func TestSecretMapWithNonStringKeys(t *testing.T) {
	v := secret(map[any]any{404: "sk-live-one", "b": []any{map[any]any{true: "sk-live-two"}}})
	if got := v.Redact("sk-live-one and sk-live-two"); got != "*** and ***" {
		t.Errorf("Redact = %q", got)
	}
}

func TestSecretPastedIntoAPath(t *testing.T) {
	const s = "pa ss/wörd"
	if got := secret(s).Redact("Get http://h/" + (&url.URL{Path: s}).EscapedPath() + "/x"); got != "Get http://h/***/x" {
		t.Errorf("Redact = %q", got)
	}
}

func TestRedactForms(t *testing.T) {
	for name, tc := range map[string]struct {
		raw      any
		in, want string
	}{
		"numbers":            {12345, "pin 12345.", "pin ***."},
		"shortest masked":    {"abcd", "abcd", "***"},
		"too short":          {"abc", "abc", "abc"},
		"empty":              {"", "abc", "abc"},
		"nil":                {nil, "<nil>", "<nil>"},
		"twice, overlapping": {"aaaa", "aaaaaaaaa", "***"},
		"newline, escaped":   {"line1\nline2", `{"k":"line1\nline2"}`, `{"k":"***"}`},
		"newline, raw":       {"line1\nline2", "line1\nline2", "***"},
		"unicode":            {"pässwörd", "pässwörd p%C3%A4ssw%C3%B6rd", "*** ***"},
	} {
		if got := secret(tc.raw).Redact(tc.in); got != tc.want {
			t.Errorf("%s: Redact = %q, want %q", name, got, tc.want)
		}
	}
}

func TestOverwrittenSecretStaysMasked(t *testing.T) {
	v := secret("first-secret")
	v.Set("s", Value{Raw: "plain"})
	if got := v.Redact("first-secret plain"); got != "*** plain" {
		t.Errorf("Redact = %q", got)
	}
}

func TestResolveFileEdges(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct{ content, want, wantErr string }{
		"trailing newline":  {"key\n", "key", ""},
		"windows newline":   {"key\r\n", "key", ""},
		"inner lines stay":  {"a\nb\n", "a\nb", ""},
		"exactly the limit": {strings.Repeat("k", maxVarFileBytes), strings.Repeat("k", maxVarFileBytes), ""},
		"one over":          {strings.Repeat("k", maxVarFileBytes+1), "", "exceeds"},
	} {
		p := filepath.Join(dir, "f")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		v, err := Resolve(map[string]config.Var{"k": {File: p}}, nil)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v", name, err)
			}
			continue
		}
		if got, _ := v.Get("k"); err != nil || got.Raw != tc.want || !got.Secret {
			t.Errorf("%s: %.20q, %v", name, got.Raw, err)
		}
	}
	if _, err := Resolve(map[string]config.Var{"k": {File: dir}}, nil); err == nil {
		t.Error("a directory accepted as a file variable")
	}
}

func TestRedactCut(t *testing.T) {
	v := secret("sk-live-0123456789")
	for name, tc := range map[string]struct{ in, want string }{
		"whole secret":          {"key sk-live-0123456789", "key ***"},
		"cut in the secret":     {"key sk-live-01", "key ***"},
		"one byte short":        {"key sk-live-012345678", "key ***"},
		"shortest start masked": {"key sk-l", "key ***"},
		"even a few characters": {"key sk-", "key ***"},
		"start not at the end":  {"sk-live-01 is wrong", "sk-live-01 is wrong"},
		"whole, then cut":       {"sk-live-0123456789 sk-live-0", "*** ***"},
		"empty":                 {"", ""},
	} {
		if got := v.RedactCut(tc.in); got != tc.want {
			t.Errorf("%s: RedactCut(%q) = %q, want %q", name, tc.in, got, tc.want)
		}
	}
}

// The original goes on through the cycle: what a copy learns must stay there.
func TestCloneIsIndependent(t *testing.T) {
	v := secret("first-secret")
	c := v.Clone()
	c.Set("s", Value{Raw: "changed"})
	c.Set("extra", Value{Raw: "second-secret", Secret: true})
	if got := c.Redact("first-secret second-secret"); got != "*** ***" {
		t.Errorf("the copy masks %q", got)
	}
	if got := v.Redact("first-secret second-secret"); got != "*** second-secret" {
		t.Errorf("the original masks %q", got)
	}
	if got, _ := v.Get("s"); got.Raw != "first-secret" || !got.Secret {
		t.Errorf("the original holds %+v", got)
	}
	if _, ok := v.Get("extra"); ok {
		t.Error("the original has a variable set on the copy")
	}
}

func FuzzRedact(f *testing.F) {
	f.Add("sk-live-123", "bad key sk-live-123")
	f.Add(`a"b\c`, `{"k":"a\"b\\c"}`)
	f.Add("pa ss/é", "")
	f.Fuzz(func(t *testing.T, s, text string) {
		if len(s) < minSecretLen || strings.Contains("***", s) || strings.Contains(s, "*") {
			return
		}
		v := secret(s)
		for _, form := range []string{s, url.QueryEscape(s), url.PathEscape(s), base64.StdEncoding.EncodeToString([]byte(s))} {
			if got := v.Redact(text + form); strings.Contains(got, form) {
				t.Fatalf("Redact(%q) = %q leaks %q", text+form, got, form)
			}
		}
	})
}
