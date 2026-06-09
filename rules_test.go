package main

import (
	"os"
	"testing"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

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

func TestEffectiveSetMasksDirRightsOnFiles(t *testing.T) {
	d := t.TempDir()
	f := d + "/file.txt"
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Directory keeps the full set.
	if got := effectiveSet(rwSet, d); got != rwSet {
		t.Errorf("dir should keep full set: got %v want %v", got, rwSet)
	}
	// Regular file is masked to file-applicable rights only (no read_dir etc.).
	got := effectiveSet(rwSet, f)
	if got != (rwSet & fileRights) {
		t.Errorf("file set not masked: got %v want %v", got, rwSet&fileRights)
	}
	if got&landlock.AccessFSSet(ll.AccessFSReadDir) != 0 {
		t.Errorf("file set must not include read_dir")
	}
	// Missing path keeps full set (IgnoreIfMissing drops it later).
	if got := effectiveSet(roSet, d+"/nope"); got != roSet {
		t.Errorf("missing path should keep full set")
	}
}
