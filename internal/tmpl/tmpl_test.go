package tmpl

import (
	"errors"
	"reflect"
	"testing"

	"go.yaml.in/yaml/v3"
)

func node(t *testing.T, src string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Content[0]
}

type cfg struct {
	URL     string            `yaml:"url"`
	Status  int               `yaml:"status"`
	Size    int64             `yaml:"size"`
	Code    string            `yaml:"code"`
	Headers map[string]string `yaml:"headers"`
}

func data(vars map[string]any) map[string]any {
	return map[string]any{"vars": vars, "target": "dev"}
}

func TestRenderTypesAndCopy(t *testing.T) {
	n := node(t, `
url: "{{ .vars.base }}/p/{{ .vars.id }}?t={{ .target }}"
status: "{{ .vars.status }}"
size: "{{ .vars.upload.size }}"
code: "{{ .vars.id }}"
headers: {Authorization: "Bearer {{ .vars.token }}", X-Plain: "200"}
`)
	out, err := Render(n, data(map[string]any{
		"base": "http://h", "id": 42, "status": 201, "token": "abc",
		"upload": map[string]any{"size": int64(5 << 20)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var got cfg
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := cfg{URL: "http://h/p/42?t=dev", Status: 201, Size: 5 << 20, Code: "42",
		Headers: map[string]string{"Authorization": "Bearer abc", "X-Plain": "200"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if n.Content[1].Value != "{{ .vars.base }}/p/{{ .vars.id }}?t={{ .target }}" {
		t.Error("Render modified its input")
	}
}

func TestRenderKeepsVariableTypes(t *testing.T) {
	n := node(t, `{key: "{{ .vars.key }}", n: "{{ .vars.n }}", on: "{{ .vars.on }}", mixed: "n={{ .vars.n }}", lit: "{{ .vars.null }}"}`)
	out, err := Render(n, data(map[string]any{"key": "0123", "n": 5, "on": true, "null": "null"}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"key": "0123", "n": 5, "on": true, "mixed": "n=5", "lit": "null"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestRenderAlias(t *testing.T) {
	doc := node(t, `
common: &auth {Authorization: "Bearer {{ .vars.token }}"}
step: {headers: *auth}
`)
	out, err := Render(doc.Content[3], data(map[string]any{"token": "abc"}))
	if err != nil {
		t.Fatal(err)
	}
	var got cfg
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Headers["Authorization"] != "Bearer abc" {
		t.Errorf("alias not rendered: %+v", got)
	}
}

func TestRenderErrors(t *testing.T) {
	vars := map[string]any{"upload": map[string]any{"size": 1}}

	_, err := Render(node(t, `url: "{{ .vars.missing }}"`), data(vars))
	var undef *UndefinedError
	if !errors.As(err, &undef) || undef.Name != "missing" {
		t.Errorf("undefined var: err = %v", err)
	}

	if _, err := Render(node(t, `size: "{{ .vars.upload.sha256 }}"`), data(vars)); err == nil {
		t.Error("missing nested key: expected error")
	}

	if _, err := Render(node(t, `url: "{{ .vars.x "`), data(vars)); err == nil {
		t.Error("malformed template: expected error")
	}
}

func TestRefs(t *testing.T) {
	cases := map[string][]string{
		"plain text":                    nil,
		"{{ .vars.a }}-{{ .vars.b.c }}": {"a", "b"},
		"{{ $.vars.a }}{{ .vars.a }}":   {"a"},
		"{{ if .vars.a }}{{ .vars.b | printf \"%s\" }}{{ else }}{{ .vars.c }}{{ end }}": {"a", "b", "c"},
		"{{ .target }} {{ .cycle.id }}": nil,
	}
	for src, want := range cases {
		got, err := Refs(src)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Refs(%q) = %v, want %v", src, got, want)
		}
	}
	if _, err := Refs("{{ .vars.a"); err == nil {
		t.Error("malformed template: expected error")
	}
}

func TestNodeRefs(t *testing.T) {
	got, err := NodeRefs(node(t, `{url: "{{ .vars.base }}/x", body: {json: {k: "{{ .vars.key }}", n: 3, again: "{{ .vars.base }}"}}}`))
	if err != nil || !reflect.DeepEqual(got, []string{"base", "key"}) {
		t.Errorf("NodeRefs = %v, %v", got, err)
	}
}

func TestPathEscape(t *testing.T) {
	out, err := Render(node(t, `url: "http://h/p/{{ .vars.id | pathescape }}?q={{ .vars.id | urlquery }}"`), data(map[string]any{"id": "a/b?c#d e"}))
	if err != nil {
		t.Fatal(err)
	}
	var got cfg
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.URL != "http://h/p/a%2Fb%3Fc%23d%20e?q=a%2Fb%3Fc%23d+e" {
		t.Errorf("url = %s", got.URL)
	}
}

func TestDigests(t *testing.T) {
	out, err := Render(node(t, `url: "{{ .vars.n | sha256 }} {{ .vars.n | sha512 }}"`), data(map[string]any{"n": int64(42)}))
	if err != nil {
		t.Fatal(err)
	}
	var got cfg
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	// Digests of the text "42", as sha256sum and sha512sum print them.
	want := "73475cb40a568e8da8a045ced110137e159f890ac4da883b6b17dc651b3a8049 " +
		"39ca7ce9ecc69f696bf7d20bb23dd1521b641f806cc7a6b724aaa6cdbffb3a023ff98ae73225156b2c6c9ceddbfc16f5453e8fa49fc10e5d96a3885546a46ef4"
	if got.URL != want {
		t.Errorf("url = %s", got.URL)
	}
}

func TestRenderNonScalarSoleValueStaysString(t *testing.T) {
	n := node(t, `{nilval: "{{ .vars.n }}", obj: "{{ .vars.m }}"}`)
	out, err := Render(n, data(map[string]any{"n": nil, "m": map[string]any{"a": 1}}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["nilval"].(string); !ok {
		t.Errorf("nil soleValue should remain string, got %#v", got["nilval"])
	}
	if _, ok := got["obj"].(string); !ok {
		t.Errorf("map soleValue should remain string, got %#v", got["obj"])
	}
}

func TestEncodingHMACAndStringHelpers(t *testing.T) {
	n := node(t, `{
		b64: "{{ printf \"%s:%s\" .vars.user .vars.pass | base64 }}",
		b64u: "{{ .vars.bin | base64url }}",
		sig: "{{ .vars.msg | hmac_sha256 .vars.key }}",
		sig2: "{{ hmac_sha256 .vars.key .vars.msg }}",
		lo: "{{ .vars.txt | trim | lower }}",
		hi: "{{ .vars.txt | trim | upper }}"
	}`)
	out, err := Render(n, data(map[string]any{
		"user": "alice",
		"pass": "s3cr3t",
		"bin":  "a+b/c=",
		"key":  "key",
		"msg":  "The quick brown fox jumps over the lazy dog",
		"txt":  "  HeRaKlEs \n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := out.Decode(&got); err != nil {
		t.Fatal(err)
	}
	// Standard RFC test vector for HMAC-SHA256("key", "The quick brown fox...").
	const wantHMAC = "f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"
	want := map[string]string{
		"b64":  "YWxpY2U6czNjcjN0",
		"b64u": "YStiL2M9",
		"sig":  wantHMAC,
		"sig2": wantHMAC,
		"lo":   "herakles",
		"hi":   "HERAKLES",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %#v\nwant %#v", got, want)
	}
	// Verify Refs still tracks both variables inside hmac_sha256.
	refs, err := Refs(`{{ .vars.msg | hmac_sha256 .vars.key }}`)
	if err != nil || !reflect.DeepEqual(refs, []string{"msg", "key"}) {
		t.Errorf("Refs(hmac_sha256) = %v, %v", refs, err)
	}
}
