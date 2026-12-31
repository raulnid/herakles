package vars

import (
	"strings"
	"testing"
)

// FuzzRedactForms: no form of a secret survives, wherever it stands and even if the
// text ends in the middle of it.
func FuzzRedactForms(f *testing.F) {
	f.Add("tok-abc-123", "Bearer ", "; rest", 0)
	f.Add("aaaa", "aaa", "aaaaa", 3)
	f.Add("p/ss w\u00f6rd\n", "https://u:", "@h/", 7)
	f.Add("abab", "ab", "ab", 1)
	f.Add("    ", "0", "0", 0)
	f.Fuzz(func(t *testing.T, secret, before, after string, n int) {
		if len(secret) < minSecretLen || strings.Contains(secret, "*") {
			return // too short is documented, and "***" itself could complete a secret with stars
		}
		v := New()
		v.Set("s", Value{Raw: secret, Secret: true})
		for _, form := range forms(secret) {
			if out := v.Redact(before + form + after); strings.Contains(out, form) {
				t.Fatalf("Redact left %q in %q", form, out)
			}
			cut := before + form[:1+(n&0xffff)%len(form)]
			if out := v.RedactCut(cut); strings.HasSuffix(out, form[:1+(n&0xffff)%len(form)]) {
				t.Fatalf("RedactCut(%q) = %q", cut, out)
			}
		}
	})
}
