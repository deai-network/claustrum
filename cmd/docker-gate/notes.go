// notes.go: what the agent is to be told.

package main

// Note is one notice. Kinds: "container-oom", "container-stopped",
// "build-uncounted" (once per gate), "limit-failed" (MB: the wanted limit).
type Note struct {
	N    int    `json:"n"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	MB   int    `json:"mb"`
}

// Notes keeps the notices, numbered from 1. Safe for simultaneous calls; the
// zero value is ready.
type Notes struct{}

func (n *Notes) Add(kind, name string, mb int) { panic("not built") }

// Since returns the notices with N > k, at most the last 50.
func (n *Notes) Since(k int) []Note { panic("not built") }
