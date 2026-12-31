package payload

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"image/png"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestExactLengthIsTheLengthSent(t *testing.T) {
	for _, kind := range []string{"random", "zip", "png"} {
		for _, size := range []Size{1, 2, 3, 4, 3071, 3072, 3073, 64 << 10, 64<<10 + 1, 200_000} {
			b, st := generate(t, kind, size)
			checkSum(t, b, st)
			if n := (&Spec{Kind: kind, Size: size}).ExactLength(); n != -1 && n != int64(len(b)) {
				t.Errorf("%s of %d: Content-Length would be %d, %d bytes sent", kind, size, n, len(b))
			}
			switch kind {
			case "png":
				if _, err := png.Decode(bytes.NewReader(b)); err != nil {
					t.Errorf("png of %d: %v", size, err)
				}
			case "zip":
				zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
				if err != nil || len(zr.File) != 1 || zr.File[0].UncompressedSize64 != uint64(size) {
					t.Errorf("zip of %d: %v", size, err)
				}
			}
		}
	}
	if n := (&Spec{Kind: "nope", Size: 1}).ExactLength(); n != -1 {
		t.Errorf("unknown kind: length %d", n)
	}
}

// At 4 GiB the dimensions must still fit the header. Only the header is read.
func TestLargestPayloadsStart(t *testing.T) {
	for _, kind := range []string{"png", "zip", "random"} {
		st, err := (&Spec{Kind: kind, Size: MaxSize}).Open()
		if err != nil {
			t.Fatal(err)
		}
		head := make([]byte, 33)
		if _, err := io.ReadFull(st, head); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		if w, h := binary.BigEndian.Uint32(head[16:]), binary.BigEndian.Uint32(head[20:]); kind == "png" && int64(w)*int64(h)*3 < MaxSize-3*1024 {
			t.Errorf("png is %dx%d", w, h)
		}
		if _, _, complete := st.Sum(); complete {
			t.Errorf("%s: complete after 33 bytes", kind)
		}
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestCloseStopsTheGenerator(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 10 {
		st, err := (&Spec{Kind: "random", Size: MaxSize}).Open()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = st.Read(make([]byte, 10))
		_ = st.Close()
		if _, err := st.Read(make([]byte, 10)); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("read after close: %v", err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
		}
	}
}

func TestOpenRejects(t *testing.T) {
	for name, s := range map[string]Spec{
		"unknown kind": {Kind: "nope", Size: 1}, "no kind": {Size: 1}, "no size": {Kind: "zip"},
		"unrendered": {Kind: "zip", Size: Templated}, "one byte over": {Kind: "zip", Size: MaxSize + 1},
	} {
		if st, err := s.Open(); err == nil {
			_ = st.Close()
			t.Errorf("%s: opened", name)
		}
	}
}

func TestGeneratorErrorsReachTheReader(t *testing.T) {
	boom := errors.New("boom")
	Register("broken-test", Kind{Write: func(w io.Writer, _ int64, _ io.Reader) error {
		_, _ = w.Write([]byte("abc"))
		return boom
	}})
	defer delete(kinds, "broken-test")
	if !Known("broken-test") {
		t.Fatal("not registered")
	}
	st, err := (&Spec{Kind: "broken-test", Size: 1}).Open()
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(st); !errors.Is(err, boom) || string(b) != "abc" {
		t.Errorf("read %q, %v", b, err)
	}
	if _, _, complete := st.Sum(); complete {
		t.Error("a payload that broke off counts as complete")
	}
	defer func() {
		if recover() == nil {
			t.Error("registering a kind twice must panic")
		}
	}()
	Register("broken-test", Kind{})
}

type limitedWriter struct{ left int }

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.left < len(p) {
		return 0, io.ErrShortWrite
	}
	w.left -= len(p)
	return len(p), nil
}

// A receiver that goes away at any point must end the generator with an error.
func TestWritersStopAtTheFirstError(t *testing.T) {
	zeros := func() io.Reader { return bytes.NewReader(make([]byte, 400_000)) }
	for _, kind := range []string{"random", "zip", "png"} {
		k, _ := lookup(kind)
		var whole bytes.Buffer
		if err := k.Write(&whole, 150_000, zeros()); err != nil {
			t.Fatal(err)
		}
		for _, room := range []int{0, 10, 40, 70_000, whole.Len() - 1} {
			if err := k.Write(&limitedWriter{left: room}, 150_000, zeros()); err == nil {
				t.Errorf("%s: no error with room for %d of %d bytes", kind, room, whole.Len())
			}
		}
		if err := k.Write(io.Discard, 150_000, strings.NewReader("short")); err == nil {
			t.Errorf("%s: no error when randomness runs out", kind)
		}
	}
}

func FuzzSize(f *testing.F) {
	for _, s := range []string{"5MiB", "0", "4GiB", "9223372036854775807", "9223372036854775807KB", "1 B", "-1", "0x10", "1e3", "'{{ x }}'"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		var s Size
		if err := yaml.Unmarshal([]byte(src), &s); err != nil {
			return
		}
		if s < 0 && s != Templated || s == Templated && !strings.Contains(src, "{") {
			t.Fatalf("%q = %d", src, s)
		}
	})
}
