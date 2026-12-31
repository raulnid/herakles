package vars

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRedactReshapedSecrets(t *testing.T) {
	for name, tc := range map[string]struct{ secret, in, leak string }{
		"trimmed":           {"tok-abc-123 \t", "bad key tok-abc-123.", "tok-abc-123"},
		"lower":             {"ToK-AbC-123", "bad key tok-abc-123.", "tok-abc"},
		"upper":             {"ToK-AbC-123", "bad key TOK-ABC-123.", "TOK-ABC"},
		"url path":          {"a b;c/d,e", `Get "http://h/a%20b;c/d,e"`, "b;c"},
		"lower case %xx":    {"p/ss=word", "Location: /?k=p%2fss%3dword", "ss%3dword"},
		"html":              {"P&ss<word", "<p>P&amp;ss&lt;word</p>", "word"},
		"json ascii":        {"contraseña-1", `{"k":"contrase\u00f1a-1"}`, "contrase"},
		"json slash":        {"ab/cd/ef", `{"k":"ab\/cd\/ef"}`, "ef"},
		"go quoted":         {"tok\x01\x7fabcd", `header "tok\x01\x7fabcd"`, "abcd"},
		"base64 offset 1":   {"super-secret-pass", "YTpzdXBlci1zZWNyZXQtcGFzcw==", "zdXBlci1zZWNyZXQtcGFzc"},
		"base64 offset 2":   {"super-secret-pass", base64.RawURLEncoding.EncodeToString([]byte("abcd super-secret-pass:x")), "dXBlci1zZWNyZXQt"},
		"base64 of trimmed": {"super-secret-pass ", base64.StdEncoding.EncodeToString([]byte("b:super-secret-pass")), "zdXBlci1zZWNyZXQt"},
	} {
		v := New()
		v.Set("k", Value{Raw: tc.secret, Secret: true})
		if got := v.Redact(tc.in); strings.Contains(got, tc.leak) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestRedactOverlappingSecrets(t *testing.T) {
	v := New()
	v.Set("login", Value{Raw: "user:hunter22", Secret: true})
	v.Set("dsn", Value{Raw: "hunter22@db.internal/prod", Secret: true})
	if got := v.Redact("dial user:hunter22@db.internal/prod: refused"); got != "dial ***: refused" {
		t.Errorf("Redact = %q", got)
	}
}

func TestSecretMapWithNonStringKeys(t *testing.T) {
	v := New()
	v.Set("m", Value{Raw: map[any]any{404: "tok-in-any-map"}, Secret: true})
	if got := v.Redact("x tok-in-any-map"); got != "x ***" {
		t.Errorf("Redact = %q", got)
	}
}

// A server chooses how many items a secret capture has, and Set is not under
// the step timeout.
func TestSetLargeSecretListIsFast(t *testing.T) {
	items := make([]any, 20_000)
	for i := range items {
		items[i] = fmt.Sprintf("%06d", i)
	}
	v := New()
	start := time.Now()
	v.Set("ids", Value{Raw: items, Secret: true})
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("storing %d secret items (180 kB of JSON) took %s", len(items), took)
	}
	if got := v.Redact("id 019999"); got != "id ***" {
		t.Errorf("Redact = %q", got)
	}
}
