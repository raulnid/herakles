package vars

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/raulnid/herakles/internal/config"
)

// benchCycle resolves the variables of one cycle and captures a session token.
func benchCycle(b *testing.B, global, target map[string]config.Var) *Vars {
	v, err := Resolve(global, target)
	if err != nil {
		b.Fatal(err)
	}
	v.Set("token", Value{Raw: "0123456789abcdef0123456789abcdef", Secret: true})
	return v
}

// BenchmarkCycleVars is the variable work of one cycle: "ok" never redacts,
// "failed" masks one error message.
func BenchmarkCycleVars(b *testing.B) {
	key := filepath.Join(b.TempDir(), "api-key")
	if err := os.WriteFile(key, []byte("s3cr3t-api-key/with+chars==\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	global := map[string]config.Var{"api_key": {File: key}}
	target := map[string]config.Var{"base_url": {Value: "https://api.example.com"}, "api_addr": {Value: "api.example.com:443"}}
	b.Run("ok", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchCycle(b, global, target)
		}
	})
	b.Run("failed", func(b *testing.B) {
		const msg = `status 502, want 2xx; body: {"error":"upstream timeout","token":"0123456789abcdef0123456789abcdef"}`
		b.ReportAllocs()
		for b.Loop() {
			benchCycle(b, global, target).Redact(msg)
		}
	})
}
