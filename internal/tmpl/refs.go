// Package tmpl renders text/template expressions inside step configs.
package tmpl

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"text/template"
	"text/template/parse"

	"go.yaml.in/yaml/v3"
)

// funcs adds URL escaping, cryptographic digests/HMAC, base64 encodings and
// basic string helpers on top of text/template's built-ins (such as urlquery).
var funcs = template.FuncMap{
	"pathescape": func(v any) string { return url.PathEscape(fmt.Sprint(v)) },
	"sha256":     func(v any) string { h := sha256.Sum256([]byte(fmt.Sprint(v))); return hex.EncodeToString(h[:]) },
	"sha512":     func(v any) string { h := sha512.Sum512([]byte(fmt.Sprint(v))); return hex.EncodeToString(h[:]) },
	"hmac_sha256": func(key, v any) string {
		mac := hmac.New(sha256.New, []byte(fmt.Sprint(key)))
		_, _ = mac.Write([]byte(fmt.Sprint(v)))
		return hex.EncodeToString(mac.Sum(nil))
	},
	"base64":    func(v any) string { return base64.StdEncoding.EncodeToString([]byte(fmt.Sprint(v))) },
	"base64url": func(v any) string { return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprint(v))) },
	"lower":     func(v any) string { return strings.ToLower(fmt.Sprint(v)) },
	"upper":     func(v any) string { return strings.ToUpper(fmt.Sprint(v)) },
	"trim":      func(v any) string { return strings.TrimSpace(fmt.Sprint(v)) },
}

// compiled is a parsed template with the variables it reads.
type compiled struct {
	*template.Template
	refs []string
}

// parsed caches templates by source: configs never change at runtime, so
// each template is parsed once. Parsed templates are safe for concurrent use.
var parsed sync.Map

func parseTemplate(src string) (*compiled, error) {
	if t, ok := parsed.Load(src); ok {
		return t.(*compiled), nil
	}
	t, err := template.New("").Option("missingkey=error").Funcs(funcs).Parse(src)
	if err != nil {
		return nil, err
	}
	c := &compiled{Template: t, refs: refsOf(t)}
	parsed.Store(src, c)
	return c, nil
}

// Refs returns the top-level variable names a template reads as .vars.NAME
// or $.vars.NAME, or index .vars "NAME", in order of first use.
//
// shortcut: inside with/range the dot changes and .vars.X is still reported;
// upgrade if someone rebinds dot to a map that has its own vars key.
func Refs(src string) ([]string, error) {
	t, err := parseTemplate(src)
	if err != nil {
		return nil, err
	}
	return slices.Clone(t.refs), nil
}

func refsOf(t *template.Template) []string {
	var out []string
	seen := map[string]bool{}
	fields(t, func(ident []string) {
		if len(ident) >= 2 && ident[0] == "vars" && !seen[ident[1]] {
			seen[ident[1]] = true
			out = append(out, ident[1])
		}
	})
	return out
}

// NodeUses reports whether a template under n reads the top-level field
// root, such as .item.
func NodeUses(n *yaml.Node, root string) bool {
	found := false
	_ = eachTemplate(n, func(s *yaml.Node) error {
		if t, err := parseTemplate(s.Value); err == nil {
			fields(t.Template, func(ident []string) { found = found || ident[0] == root })
		}
		return nil
	})
	return found
}

// fields calls add with the identifiers of every field a template reads from
// the root data, as .a.b or $.a.b.
func fields(t *template.Template, add func(ident []string)) {
	var walk func(parse.Node)
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, c := range n.Nodes {
					walk(c)
				}
			}
		case *parse.ActionNode:
			walk(n.Pipe)
		case *parse.PipeNode:
			if n != nil {
				for _, c := range n.Cmds {
					walk(c)
				}
			}
		case *parse.CommandNode:
			if name, ok := indexedVar(n.Args); ok {
				add([]string{"vars", name})
			}
			for _, a := range n.Args {
				walk(a)
			}
		case *parse.FieldNode:
			add(n.Ident)
		case *parse.VariableNode:
			if len(n.Ident) > 1 && n.Ident[0] == "$" {
				add(n.Ident[1:])
			}
		case *parse.ChainNode:
			walk(n.Node)
		case *parse.IfNode:
			walkBranch(&n.BranchNode, walk)
		case *parse.WithNode:
			walkBranch(&n.BranchNode, walk)
		case *parse.RangeNode:
			walkBranch(&n.BranchNode, walk)
		}
	}
	if t.Tree != nil { //nolint:staticcheck // nil check needs the field
		walk(t.Root)
	}
}

// indexedVar returns NAME for index .vars "NAME", which would render a missing
// variable as <no value>.
func indexedVar(args []parse.Node) (string, bool) {
	if len(args) < 3 || args[0].String() != "index" {
		return "", false
	}
	name, ok := args[2].(*parse.StringNode)
	if !ok || (args[1].String() != ".vars" && args[1].String() != "$.vars") {
		return "", false
	}
	return name.Text, true
}

func walkBranch(b *parse.BranchNode, walk func(parse.Node)) {
	walk(b.Pipe)
	walk(b.List)
	walk(b.ElseList)
}

// NodeRefs returns the variable names referenced anywhere under n, once each
// in order of first use, or the first malformed template.
func NodeRefs(n *yaml.Node) ([]string, error) {
	var out []string
	err := eachTemplate(n, func(s *yaml.Node) error {
		r, err := Refs(s.Value)
		for _, name := range r {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
		return err
	})
	return out, err
}

// eachTemplate calls fn for every string scalar under n that holds a template.
func eachTemplate(n *yaml.Node, fn func(*yaml.Node) error) error {
	switch n.Kind {
	case yaml.AliasNode:
		return eachTemplate(n.Alias, fn)
	case yaml.ScalarNode:
		if n.ShortTag() == "!!str" && strings.Contains(n.Value, "{{") {
			return fn(n)
		}
		return nil
	}
	for _, c := range n.Content {
		if err := eachTemplate(c, fn); err != nil {
			return err
		}
	}
	return nil
}
