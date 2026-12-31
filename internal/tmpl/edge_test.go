package tmpl

import (
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"
)

// render renders one scalar and returns what a Go value decodes from it.
func render(t *testing.T, src string, vars map[string]any) (any, error) {
	t.Helper()
	out, err := Render(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: src}, data(vars))
	if err != nil {
		return nil, err
	}
	var got any
	err = out.Decode(&got)
	return got, err
}

// Ids captured from JSON are numbers as often as strings, and every helper
// must take both: the docs tell everyone to write {{ .vars.id | pathescape }}.
func TestHelpersTakeAnyScalar(t *testing.T) {
	for _, v := range []any{json.Number("42"), 42, int64(42), uint64(42), 42.0, "42"} {
		for src, want := range map[string]string{
			"/p/{{ .vars.v | pathescape }}":  "/p/42",
			"q={{ .vars.v | urlquery }}":     "q=42",
			"x{{ .vars.v | base64 }}":        "xNDI=",
			"x{{ .vars.v | base64url }}":     "xNDI",
			"x{{ .vars.v | upper | lower }}": "x42",
			"x{{ .vars.v | trim }}":          "x42",
		} {
			got, err := render(t, src, map[string]any{"v": v})
			if err != nil {
				t.Errorf("%s with %T: %v", src, v, err)
			} else if got != want {
				t.Errorf("%s with %T = %v, want %s", src, v, got, want)
			}
		}
	}
}

func TestPathEscapeKeepsOneSegment(t *testing.T) {
	for in, want := range map[string]string{
		"a/b":        "a%2Fb",
		"a?b#c":      "a%3Fb%23c",
		"100%":       "100%25",
		"%2F":        "%252F",
		"é 漢":        "%C3%A9%20%E6%BC%A2",
		"a\r\nb\x00": "a%0D%0Ab%00",
		"":           "",
	} {
		got, err := render(t, "/{{ .vars.v | pathescape }}", map[string]any{"v": in})
		if err != nil || got != "/"+want {
			t.Errorf("pathescape(%q) = %v, %v, want /%s", in, got, err, want)
		}
	}
}

// index reads a variable too. Untracked, a missing one renders as "<no value>"
// and goes out in the request.
func TestIndexedVariablesAreTracked(t *testing.T) {
	for _, src := range []string{`{{ index .vars "ghost" }}`, `{{ index $.vars "ghost" "sha256" }}`, `{{ if (index .vars "ghost") }}x{{ end }}`} {
		if got, err := Refs(src); err != nil || !reflect.DeepEqual(got, []string{"ghost"}) {
			t.Errorf("Refs(%s) = %v, %v", src, got, err)
		}
		var undef *UndefinedError
		if got, err := render(t, src, nil); !errors.As(err, &undef) || undef.Name != "ghost" {
			t.Errorf("render(%s) = %v, %v, want an undefined variable", src, got, err)
		}
	}
	got, err := render(t, `x{{ index .vars "id" }}{{ index .vars.list 1 }}`, map[string]any{"id": 7, "list": []any{1, 2}})
	if err != nil || got != "x72" {
		t.Errorf("defined variables: %v, %v", got, err)
	}
	if got, err := Refs(`{{ index .vars.list 1 }}{{ index .item "k" }}`); err != nil || !reflect.DeepEqual(got, []string{"list"}) {
		t.Errorf("index of something else: %v, %v", got, err)
	}
}

func TestSoleVariableKeepsItsType(t *testing.T) {
	for name, tc := range map[string]struct {
		v    any
		want any
	}{
		"beyond 2^53":        {json.Number("9007199254740993"), 9007199254740993},
		"negative":           {json.Number("-1"), -1},
		"bool":               {false, false},
		"zero":               {0, 0},
		"empty string":       {"", ""},
		"number in a string": {"0123", "0123"},
		"bool in a string":   {"true", "true"},
		"null in a string":   {"~", "~"},
		"template text":      {"{{ .vars.other }}", "{{ .vars.other }}"},
		"multi-line":         {"a\nb: c\n", "a\nb: c\n"},
	} {
		if got, err := render(t, "{{ .vars.v }}", map[string]any{"v": tc.v}); err != nil || got != tc.want {
			t.Errorf("%s: %#v, %v, want %#v", name, got, err, tc.want)
		}
	}
}

func TestTemplatesInKeysAndLists(t *testing.T) {
	out, err := Render(node(t, `{"k-{{ .vars.a }}": ["{{ .vars.b }}", {deep: "{{ .vars.a }}{{ .vars.b }}"}]}`), data(map[string]any{"a": "x", "b": 2}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"k-x": []any{2, map[string]any{"deep": "x2"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v", got)
	}
}

func TestNodeUses(t *testing.T) {
	for src, want := range map[string]bool{
		`{a: "{{ .item }}"}`:                          true,
		`{a: [{b: "{{ .item.id | pathescape }}"}]}`:   true,
		`{a: "{{ $.item }}"}`:                         true,
		`{"{{ .item }}": 1}`:                          true,
		`{a: "{{ if .target }}{{ .item }}{{ end }}"}`: true,
		`{a: "{{ .vars.item }}"}`:                     false,
		`{a: ".item", b: item}`:                       false,
		`{a: "{{ .item"}`:                             false, // malformed, reported by NodeRefs
	} {
		if got := NodeUses(node(t, src), "item"); got != want {
			t.Errorf("NodeUses(%s) = %v", src, got)
		}
	}
}

func TestConcurrentRender(t *testing.T) {
	n := node(t, `{url: "{{ .vars.v }}/concurrent"}`)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			out, err := Render(n, data(map[string]any{"v": i}))
			if err != nil || out.Content[1].Value != string(rune('0'+i))+"/concurrent" {
				t.Errorf("target %d: %v, %v", i, out, err)
			}
		})
	}
	wg.Wait()
}

func FuzzRender(f *testing.F) {
	for _, s := range []string{"{{ .vars.v }}", "a{{ .vars.v | pathescape }}", `{{ index .vars "v" }}`, "{{ range .vars.l }}{{ . }}{{ end }}", "{{ with $x := .vars.v }}{{ $x }}{{ end }}", "{{ .vars.v.w }}", "{{"} {
		f.Add(s, "a/b {{ .vars.w }}")
	}
	f.Fuzz(func(t *testing.T, src, v string) {
		refs, perr := Refs(src)
		out, err := Render(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: src}, data(map[string]any{"v": v, "l": []any{v}}))
		if !strings.Contains(src, "{{") {
			if err != nil || out.Value != src {
				t.Fatalf("plain text changed: %q, %v", out.Value, err)
			}
			return
		}
		if perr != nil {
			if err == nil {
				t.Fatalf("rendered a malformed template: %v", perr)
			}
			return
		}
		for _, r := range refs {
			var undef *UndefinedError
			if r != "v" && r != "l" && !errors.As(err, &undef) {
				t.Fatalf("%q is undefined, err = %v", r, err)
			}
		}
		seg, err := Render(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "{{ .vars.v | pathescape }}"}, data(map[string]any{"v": v}))
		if err != nil || strings.ContainsAny(seg.Value, "/?# \r\n") {
			t.Fatalf("pathescape(%q) = %v, %v", v, seg, err)
		}
		if back, err := url.PathUnescape(seg.Value); err != nil || back != v {
			t.Fatalf("pathescape(%q) does not round-trip: %q, %v", v, back, err)
		}
	})
}
