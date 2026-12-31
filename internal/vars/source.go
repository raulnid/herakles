package vars

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/raulnid/herakles/internal/config"
)

// maxVarFileBytes caps file-backed variable reads so an accidental huge file
// or special device cannot OOM the process.
const maxVarFileBytes = 1 << 20

// Resolve builds a fresh Vars for one cycle of one target. Target vars
// override global ones. Files and environment variables are read on every
// call, so a rotated secret is picked up on the next cycle.
func Resolve(global, target map[string]config.Var) (*Vars, error) {
	all := maps.Clone(global)
	if all == nil {
		all = map[string]config.Var{}
	}
	maps.Copy(all, target)

	v := New()
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(all)) { // stable error order
		src := all[name]
		var raw any
		switch {
		case src.File != "":
			b, err := readBounded(src.File, maxVarFileBytes)
			if err != nil {
				errs = append(errs, fmt.Errorf("var %q: %w", name, err))
				continue
			}
			raw = strings.TrimRight(string(b), "\r\n")
		case src.Env != "":
			s, ok := os.LookupEnv(src.Env)
			if !ok {
				errs = append(errs, fmt.Errorf("var %q: environment variable %s is not set", name, src.Env))
				continue
			}
			raw = s
		default:
			raw = src.Value
		}
		// File vars are always secret: they exist to keep secrets out of the YAML.
		v.Set(name, Value{Raw: raw, Secret: src.Secret || src.File != ""})
	}
	return v, errors.Join(errs...)
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: exceeds %d byte limit", path, limit)
	}
	return b, nil
}
