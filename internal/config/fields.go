package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"
)

// DecodeFields decodes a mapping into the given fields. Types with their own
// UnmarshalYAML use it to stay as strict as the rest of the file, because
// yaml.Node.Decode is not: it rejects unknown and duplicate keys and applies
// merge keys (<<).
func DecodeFields(n *yaml.Node, what string, fields map[string]any) error {
	m, err := mapping(n, what)
	if err != nil {
		return err
	}
	return decodeFields(m, what, fields)
}

func mapping(n *yaml.Node, what string) (map[string]yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: %s must be a mapping", n.Line, what)
	}
	var m map[string]yaml.Node
	err := n.Decode(&m)
	return m, err
}

func decodeFields(m map[string]yaml.Node, what string, fields map[string]any) error {
	names := slices.Sorted(maps.Keys(m))
	for _, k := range names {
		if v := m[k]; fields[k] == nil {
			return fmt.Errorf("line %d: field %s not found in %s", v.Line, k, what)
		}
	}
	var all yaml.TypeError
	for _, k := range names {
		v := m[k]
		err := v.Decode(fields[k])
		var te *yaml.TypeError
		if errors.As(err, &te) {
			all.Errors = append(all.Errors, te.Errors...)
		} else if err != nil {
			return err
		}
	}
	if len(all.Errors) > 0 {
		return &all
	}
	return nil
}

// maxAliased caps the values that aliases add to one step or variable: nested
// ones multiply, so a few lines could fill the memory.
const maxAliased = 100_000

// inline copies n with every alias replaced by its value, so a step config
// stands on its own when it is rendered or encoded. Unquoted dates become the
// text they were written as: neither JSON nor a template has a date type.
func inline(n *yaml.Node) (*yaml.Node, error) {
	open, aliased := map[*yaml.Node]bool{}, 0
	var expand func(n *yaml.Node, inAlias bool) (*yaml.Node, error)
	expand = func(n *yaml.Node, inAlias bool) (*yaml.Node, error) {
		if n.Kind == yaml.AliasNode {
			n, inAlias = n.Alias, true
		}
		if open[n] {
			return nil, fmt.Errorf("line %d: anchor %q contains itself", n.Line, n.Anchor)
		}
		if inAlias {
			if aliased++; aliased > maxAliased {
				return nil, fmt.Errorf("line %d: aliases expand to more than %d values", n.Line, maxAliased)
			}
		}
		open[n] = true
		defer delete(open, n)
		c := *n
		c.Anchor = ""
		if c.ShortTag() == "!!timestamp" {
			c.Tag = "!!str"
		}
		keys := map[string]int{}
		for i := 0; n.Kind == yaml.MappingNode && i < len(n.Content); i += 2 {
			k := n.Content[i]
			if line, dup := keys[k.Value]; dup && k.Kind == yaml.ScalarNode {
				return nil, fmt.Errorf("line %d: mapping key %q already defined at line %d", k.Line, k.Value, line)
			}
			keys[k.Value] = k.Line
		}
		c.Content = make([]*yaml.Node, len(n.Content))
		for i, ch := range n.Content {
			var err error
			if c.Content[i], err = expand(ch, inAlias); err != nil {
				return nil, err
			}
		}
		return &c, nil
	}
	return expand(n, false)
}
