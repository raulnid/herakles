package tmpl

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

// Step configs of examples/herakles.yaml, from one template to a multipart upload.
var benchSteps = map[string]string{
	"get": `
url: "{{ .vars.base_url }}/auth/me"
headers: {Authorization: "Bearer {{ .vars.token }}"}
assert: {jsonpath: {$.user: synthetic}}`,
	"upload": `
method: POST
url: "{{ .vars.base_url }}/projects"
headers: {Authorization: "Bearer {{ .vars.token }}"}
body:
  multipart:
    name: "synthetic-{{ .cycle.id }}"
    file: {payload: {kind: zip, size: 5MiB, as: upload}}
assert: {status: [201]}
capture: {project_id: {jsonpath: $.id}}`,
	"download": `
url: "{{ .vars.base_url }}/projects/{{ .vars.project_id | pathescape }}/file"
headers: {Authorization: "Bearer {{ .vars.token }}"}
assert:
  sha256: "{{ .vars.upload.sha256 }}"
  sha256_header: Content-Digest
  size: "{{ .vars.upload.size }}"`,
}

func BenchmarkRender(b *testing.B) {
	data := map[string]any{
		"vars": map[string]any{
			"base_url": "https://api.example.com", "api_key": "demo-api-key",
			"token": "0123456789abcdef0123456789abcdef", "project_id": "0123456789abcdef",
			"upload": map[string]any{"sha256": "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9", "size": int64(5 << 20)},
		},
		"target": "dev",
		"cycle":  map[string]any{"id": "0badc0de", "start": int64(1700000000)},
	}
	for _, name := range []string{"get", "upload", "download"} {
		b.Run(name, func(b *testing.B) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(benchSteps[name]), &doc); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Render(doc.Content[0], data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
