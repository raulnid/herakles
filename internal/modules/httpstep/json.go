package httpstep

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/ohler55/ojg/jp"
)

// document is a JSON response in the form jp needs: objects in document order
// and numbers it can compare. get turns its matches into plain values.
type document struct {
	root   any
	floats map[*float64]json.Number // the source text, so 1.50 and big integers stay exact
}

// object keeps the order of its keys: a Go map would make the first match of a
// wildcard path a random one.
type object struct {
	keys   []string
	values map[string]any
}

var _ jp.Keyed = (*object)(nil)

func (o *object) Keys() []string { return o.keys }

func (o *object) ValueForKey(key string) (any, bool) {
	v, ok := o.values[key]
	return v, ok
}

func (o *object) SetValueForKey(key string, value any) {
	if _, dup := o.values[key]; !dup {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value // the last duplicate wins, as in encoding/json
}

func (o *object) RemoveValueForKey(key string) {
	delete(o.values, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

func parseJSON(b []byte) (*document, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	d := &document{floats: map[*float64]json.Number{}}
	var err error
	if d.root, err = d.value(dec, 0); err != nil {
		return nil, fmt.Errorf("response is not JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("response is not JSON: data after the first value")
	}
	return d, nil
}

func (d *document) value(dec *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("nested deeper than %d levels", maxDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		if depth > 0 && errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch tok := tok.(type) {
	case json.Number:
		return d.number(tok), nil
	case json.Delim:
		var out any
		if tok == '[' {
			list := []any{}
			for dec.More() {
				v, err := d.value(dec, depth+1)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			out = list
		} else {
			o := &object{values: map[string]any{}}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := d.value(dec, depth+1)
				if err != nil {
					return nil, err
				}
				o.SetValueForKey(k.(string), v) // Token rejects any other key
			}
			out = o
		}
		if _, err = dec.Token(); errors.Is(err, io.EOF) { // the closing bracket
			err = io.ErrUnexpectedEOF
		}
		return out, err
	}
	return tok, nil // string, bool or nil
}

func (d *document) number(n json.Number) any {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil && n != "-0" {
		return i
	}
	f, _ := n.Float64() // out of range is ±Inf, which still compares
	d.floats[&f] = n
	return &f
}

func (d *document) get(x jp.Expr) []any {
	out := []any{}
	for _, v := range x.Get(d.root) {
		out = append(out, d.plain(v))
	}
	return out
}

// plain returns v as encoding/json decodes it with UseNumber.
func (d *document) plain(v any) any {
	switch v := v.(type) {
	case int64:
		return json.Number(strconv.FormatInt(v, 10))
	case *float64:
		return d.floats[v]
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = d.plain(v[i])
		}
		return out
	case *object:
		out := make(map[string]any, len(v.keys))
		for k, e := range v.values {
			out[k] = d.plain(e)
		}
		return out
	}
	return v
}

// canonical gives values that mean the same in JSON the same form: 5.0 becomes
// 5, and the maps YAML makes of keys such as 404 get string keys.
func canonical(v any) any {
	switch v := v.(type) {
	case json.Number:
		if _, err := strconv.ParseInt(string(v), 10, 64); err == nil && v != "-0" {
			return v
		}
		if _, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			return v
		}
		if f, err := v.Float64(); err == nil {
			return canonical(f)
		}
	case float64:
		if v == 0 {
			return 0 // JSON would keep the sign of -0
		}
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = canonical(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = canonical(e)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[fmt.Sprint(k)] = canonical(e)
		}
		return out
	}
	return v
}
