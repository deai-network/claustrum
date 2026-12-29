// notes.go: what the agent is to be told.

package main

import (
	"slices"
	"sync"
)

// Note is one notice. Kinds: "container-oom", "container-stopped",
// "build-uncounted" (once per gate), "limit-failed" (MB: the wanted limit).
type Note struct {
	N    int    `json:"n"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	MB   int    `json:"mb"`
	// Of a "container-oom" only (oom.go); absent where not known.
	ID    string `json:"id,omitempty"`    // the container's
	Kills int    `json:"kills,omitempty"` // programs ended since its last notice
	Limit string `json:"limit,omitempty"` // "own": the container's; "below": not reached
}

// notesKept is how many notices are kept; the numbering goes on.
const notesKept = 50

// Notes keeps the notices, numbered from 1. Safe for simultaneous calls; the
// zero value is ready.
type Notes struct {
	mu   sync.Mutex
	last int // the number of the newest note
	kept []Note
}

func (n *Notes) Add(kind, name string, mb int) {
	n.add(Note{Kind: kind, Name: name, MB: mb})
}

// add is Add for a notice that says more; it gives it its number.
func (n *Notes) add(note Note) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.last++
	note.N = n.last
	n.kept = append(n.kept, note)
	if len(n.kept) > notesKept {
		n.kept = slices.Delete(n.kept, 0, len(n.kept)-notesKept)
	}
}

// Since returns the notices with N > k, at most the last 50; never nil.
func (n *Notes) Since(k int) []Note {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []Note{}
	for _, note := range n.kept {
		if note.N > k {
			out = append(out, note)
		}
	}
	return out
}
