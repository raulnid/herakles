package tmpl

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

// FuzzCapturedValueIsData: a value from a response is never run as a template
// nor read as YAML structure.
func FuzzCapturedValueIsData(f *testing.F) {
	for _, s := range []string{"{{ .vars.key }}", "{{", "a: b", "&x *x", "", "true", "0x10", "null", "!!binary x", "\r\n- a", "<<"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, captured string) {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(`{plain: "{{ .vars.x }}", block: 'a{{ .vars.x }}'}`), &doc); err != nil {
			t.Fatal(err)
		}
		n, err := Render(&doc, map[string]any{"vars": map[string]any{"x": captured, "key": "secret"}})
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := n.Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out["plain"] != captured || out["block"] != "a"+captured {
			t.Errorf("captured %q became %q", captured, out)
		}
	})
}
