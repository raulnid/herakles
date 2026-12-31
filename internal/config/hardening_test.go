package config

import (
	"fmt"
	"strings"
	"testing"
)

func step(s string) string {
	return "targets: [{name: prod, safe: true}]\nlabors: [{name: l, steps: [" + s + "]}]\n"
}

func TestDuplicateKeysInStepsRejected(t *testing.T) {
	for _, src := range []string{
		"{name: s, mutating: true, http: {}, mutating: false}",
		"{name: s, http: {}, retry: {attempts: 2, attempts: 100}}",
		"{name: s, http: {assert: {headers: {X: {equals: a, equals: b}}}}}",
	} {
		c, err := Parse([]byte(step(src)))
		if err == nil {
			t.Errorf("%s accepted, mutating = %v on a safe target", src, c.Labors[0].Steps[0].Mutating)
		} else if !strings.Contains(err.Error(), "already defined") {
			t.Errorf("%s: err = %v", src, err)
		}
	}
}

func TestAliasExpansionBounded(t *testing.T) {
	var bomb strings.Builder
	bomb.WriteString("{name: s, http: {a0: &a0 [x,x,x,x,x,x,x,x,x,x]")
	for i := 1; i < 9; i++ {
		fmt.Fprintf(&bomb, ", a%d: &a%d [%s*a%d ]", i, i, strings.Repeat(fmt.Sprintf("*a%d ,", i-1), 9), i-1)
	}
	bomb.WriteString("}}")
	for name, src := range map[string]string{
		"billion laughs": bomb.String(),
		"cycle":          "{name: s, http: &x {body: {json: *x}}}",
	} {
		if _, err := Parse([]byte(step(src))); err == nil || !strings.Contains(err.Error(), "alias") && !strings.Contains(err.Error(), "contains itself") {
			t.Errorf("%s: err = %v, want an alias error", name, err)
		}
	}
	if _, err := Parse([]byte(step("{name: s, http: {headers: &h {A: b}, body: {json: [*h , *h ]}}}"))); err != nil {
		t.Errorf("ordinary aliases rejected: %v", err)
	}
}

func TestSecondDocumentNotDropped(t *testing.T) {
	c, err := Parse([]byte(base + "---\nlabors: [{name: ignored, steps: [{name: s, http: {}}]}]\n"))
	if err == nil {
		t.Errorf("the second document was dropped without a word: %d labor", len(c.Labors))
	}
	for _, end := range []string{"---\n", "...\n", "---\n# nothing here\n"} {
		if _, err := Parse([]byte(base + end)); err != nil {
			t.Errorf("trailing %q: %v", end, err)
		}
	}
}
