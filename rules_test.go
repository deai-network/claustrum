package main

import "testing"

func TestBuildRulesCount(t *testing.T) {
	g := grants{
		ro:  []string{"/etc"},
		rox: []string{"/usr", "/bin"},
		rw:  []string{"/tmp/work"},
		rwx: nil,
	}
	rules := buildRules(g)
	if len(rules) != 4 {
		t.Fatalf("expected 4 rules, got %d", len(rules))
	}
}

func TestBuildRulesEmpty(t *testing.T) {
	if len(buildRules(grants{})) != 0 {
		t.Fatalf("expected no rules for empty grants")
	}
}
