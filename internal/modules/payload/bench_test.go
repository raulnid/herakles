package payload

import (
	"io"
	"testing"
)

// BenchmarkGenerate streams and hashes one 5 MiB payload, the size of the
// example journey, in the 32 KiB reads io.Copy does.
func BenchmarkGenerate(b *testing.B) {
	for _, kind := range []string{"random", "zip", "png"} {
		b.Run(kind, func(b *testing.B) {
			sp := &Spec{Kind: kind, Size: 5 << 20}
			buf := make([]byte, 32<<10)
			b.ReportAllocs()
			b.SetBytes(int64(sp.Size))
			for b.Loop() {
				st, err := sp.Open()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, st, buf); err != nil {
					b.Fatal(err)
				}
				st.Sum()
			}
		})
	}
}
