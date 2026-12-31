// Package payload generates synthetic files in memory, streamed and hashed on
// the fly, so an upload can later be checked against its download.
//
// New kinds register a Kind from init:
//
//	func init() { payload.Register("pdf", payload.Kind{ContentType: "application/pdf", Ext: "pdf", Write: writePDF}) }
package payload

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	mrand "math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/module"
)

// Kind writes about size bytes of incompressible content to w, reading
// randomness from rng. ExactSize is optional and returns the exact wire length
// for raw uploads when it is known ahead of time (-1 otherwise).
type Kind struct {
	ContentType string
	Ext         string
	ExactSize   func(size int64) int64
	Write       func(w io.Writer, size int64, rng io.Reader) error
}

var (
	mu    sync.RWMutex
	kinds = map[string]Kind{}
)

func Register(name string, k Kind) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := kinds[name]; dup {
		panic(fmt.Sprintf("payload kind %q registered twice", name))
	}
	kinds[name] = k
}

func lookup(name string) (Kind, bool) {
	mu.RLock()
	defer mu.RUnlock()
	k, ok := kinds[name]
	return k, ok
}

// MaxSize bounds payloads: a probe never needs more, and it keeps PNG
// dimensions within their 32-bit fields.
const MaxSize = 4 << 30

// Spec is the YAML form: {kind: zip, size: 5MiB, as: upload}.
type Spec struct {
	Kind string `yaml:"kind"`
	Size Size   `yaml:"size"`
	// As names the variable that receives {sha256, size} after the upload.
	As string `yaml:"as"`
}

func (s *Spec) UnmarshalYAML(n *yaml.Node) error {
	return config.DecodeFields(n, "payload", map[string]any{"kind": &s.Kind, "size": &s.Size, "as": &s.As})
}

// Known reports whether kind is registered.
func Known(kind string) bool { _, ok := lookup(kind); return ok }

func (s *Spec) Validate() error {
	if _, ok := lookup(s.Kind); !ok {
		return fmt.Errorf("payload: unknown kind %q", s.Kind)
	}
	return s.Size.Check()
}

func (s *Spec) ContentType() string { k, _ := lookup(s.Kind); return k.ContentType }

func (s *Spec) Filename() string { k, _ := lookup(s.Kind); return "payload." + k.Ext }

// ExactLength returns the exact byte length of the generated stream when known,
// or -1 for variable-length kinds that must be sent chunked.
func (s *Spec) ExactLength() int64 {
	k, ok := lookup(s.Kind)
	if !ok || k.ExactSize == nil {
		return -1
	}
	return k.ExactSize(int64(s.Size))
}

// Open starts generating the payload. The stream must be read to EOF (or
// closed) to release the generator goroutine.
func (s *Spec) Open() (*Stream, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	k, _ := lookup(s.Kind)
	var seed [16]byte
	_, _ = rand.Read(seed[:]) // never fails
	rng := pcgReader{mrand.NewPCG(binary.LittleEndian.Uint64(seed[:]), binary.LittleEndian.Uint64(seed[8:]))}

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(k.Write(pw, int64(s.Size), rng)) }()
	return &Stream{r: pr, h: sha256.New()}, nil
}

// pcgReader streams random bytes. Payloads must be incompressible, not secret,
// and generating them counts in the upload rate, so speed matters more than a cipher.
type pcgReader struct{ *mrand.PCG }

func (r pcgReader) Read(p []byte) (int, error) {
	n := len(p)
	for ; len(p) >= 8; p = p[8:] {
		binary.LittleEndian.PutUint64(p, r.Uint64())
	}
	if len(p) > 0 {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], r.Uint64())
		copy(p, tail[:])
	}
	return n, nil
}

// Stream hashes and counts the bytes as they are read.
type Stream struct {
	r *io.PipeReader

	mu  sync.Mutex
	h   hash.Hash
	n   int64
	eof bool
}

func (st *Stream) Read(p []byte) (int, error) {
	n, err := st.r.Read(p)
	st.mu.Lock()
	st.h.Write(p[:n])
	st.n += int64(n)
	st.eof = st.eof || errors.Is(err, io.EOF)
	st.mu.Unlock()
	return n, err
}

func (st *Stream) Close() error { return st.r.Close() }

// Sum is the hex sha256 and size of the payload; complete is false until the
// stream has been read to EOF.
func (st *Stream) Sum() (sum string, size int64, complete bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return hex.EncodeToString(st.h.Sum(nil)), st.n, st.eof
}

// Size is a byte count written as 1024, 10KB or 5MiB.
type Size int64

// Templated is the size of an unrendered spec, known only at run time.
const Templated Size = -1

// Check reports a size no payload can have.
func (s Size) Check() error {
	if s <= 0 || s > MaxSize {
		return errors.New("payload: size must be between 1 byte and 4GiB")
	}
	return nil
}

var (
	sizeRe   = regexp.MustCompile(`^(\d+)\s*([KMG]i?B|B)?$`)
	sizeMult = map[string]int64{
		"":    1,
		"B":   1,
		"KB":  1e3,
		"MB":  1e6,
		"GB":  1e9,
		"KiB": 1 << 10,
		"MiB": 1 << 20,
		"GiB": 1 << 30,
	}
)

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	if module.Templated(n.Value) {
		*s = Templated
		return nil
	}
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(n.Value))
	if m == nil {
		return fmt.Errorf("line %d: invalid size %q, want e.g. 512, 10KB or 5MiB", n.Line, n.Value)
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return err
	}
	mult := sizeMult[m[2]]
	if v > math.MaxInt64/mult {
		return fmt.Errorf("line %d: size %q overflows int64", n.Line, n.Value)
	}
	*s = Size(v * mult)
	return nil
}
