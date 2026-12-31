package main

import (
	"os"
	"testing"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
)

// FuzzValidate: any file is either valid or an error, never a crash.
func FuzzValidate(f *testing.F) {
	for _, file := range []string{"../../examples/herakles.yaml", "../../internal/config/testdata/valid.yaml", "../../internal/config/testdata/invalid.yaml"} {
		b, err := os.ReadFile(file)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte("targets: [{name: a}]\nlabors: [{name: l, steps: [{name: s, http: &x {body: {json: *x}}}]}]"))
	f.Add([]byte("targets: [{name: a}]\nlabors: [{name: l, steps: [{name: s, foreach: x, dns: {<<: {name: a}}}]}]\n---\n"))
	f.Fuzz(func(_ *testing.T, src []byte) {
		if c, err := config.Parse(src); err == nil {
			_ = engine.Validate(c)
		}
	})
}
