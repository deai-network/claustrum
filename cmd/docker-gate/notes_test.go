package main

import (
	"reflect"
	"sync"
	"testing"
)

func TestNotesSince(t *testing.T) {
	var n Notes
	if got := n.Since(0); got == nil || len(got) != 0 {
		t.Fatalf("empty: %#v", got)
	}
	n.Add("container-oom", "db", 1024)
	n.Add("build-uncounted", "", 0)
	want := []Note{{N: 1, Kind: "container-oom", Name: "db", MB: 1024}, {N: 2, Kind: "build-uncounted"}}
	if got := n.Since(0); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	if got := n.Since(1); !reflect.DeepEqual(got, want[1:]) {
		t.Fatal(got)
	}
	if got := n.Since(2); got == nil || len(got) != 0 {
		t.Fatalf("nothing new: %#v", got)
	}
}

func TestNotesKeepTheLast50OfSimultaneousAdds(t *testing.T) {
	var n Notes
	var wg sync.WaitGroup
	for range 120 {
		wg.Add(1)
		go func() { defer wg.Done(); n.Add("container-oom", "db", 1) }()
	}
	wg.Wait()
	got := n.Since(0)
	if len(got) != 50 || len(n.kept) != 50 {
		t.Fatal(len(got), len(n.kept))
	}
	for i, note := range got {
		if note.N != 71+i {
			t.Fatal(i, note.N)
		}
	}
	got[0].Name = "changed"
	if n.Since(0)[0].Name != "db" {
		t.Fatal("Since hands out its own memory")
	}
	n.Add("container-oom", "db", 1)
	if last := n.Since(120); len(last) != 1 || last[0].N != 121 {
		t.Fatal(last)
	}
}
