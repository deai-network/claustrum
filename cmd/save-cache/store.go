package main

import (
	"errors"
	"io"
)

// Sum is the SHA-256 of a file's contents: the only name the cache knows them
// by.
type Sum [32]byte

var (
	// ErrGone: the contents aren't there, or what is there is damaged.
	ErrGone = errors.New("the contents are gone")
	// ErrFull: there is no room for it. It comes wrapped, as errNoRoom or
	// errDiskFull: ask with errors.Is, never ==.
	ErrFull = errors.New("no room in the cache")
	// ErrWrong: what was given is not what the checksum says.
	ErrWrong = errors.New("the contents don't have their checksum")
)

// Use is what a session did to the cache. It goes into the last line of "lay",
// "fill" and "trim" and is the door's answer to the end.
type Use struct {
	Used   int64  `json:"used"`   // bytes the whole cache takes
	Agents int    `json:"agents"` // agents that are in it
	Kept   bool   `json:"kept"`   // this agent's contents are kept
	Why    string `json:"why"`    // if not: "too-large", "no-room" or "disk-full"; else ""
}

// Store holds one agent's contents. "lay" and "fill" use it without knowing
// whether it is on the disk (openStore) or behind the door (dialDoor).
//
// Its methods are called from one goroutine at a time.
//
// alive is what a method calls while it takes long, before it can answer: for
// Read after each pack that was opened, and where room is made or a lock is
// waited for. It is never nil; where nobody has to
// know, pass nobody. It is called on the caller's goroutine or one at a time.
type Store interface {
	// Have says for each checksum whether its contents are there.
	Have(sums []Sum) ([]bool, error)
	// Read writes the contents to w. ErrGone comes before the first byte.
	Read(sum Sum, alive func(), w io.Writer) error
	// Write keeps the size bytes that r gives: ErrFull, ErrWrong. It may
	// return before r is read to its end; a caller that needs the rest of r
	// reads it itself.
	Write(sum Sum, size int64, alive func(), r io.Reader) error
	// Drop removes everything of this agent that keep doesn't name.
	Drop(keep []Sum, alive func()) error
	// Finish ends the session with the store: nothing is called after it. Kept
	// and Why of its Use are the store's (the numbers are cache.use's).
	Finish(alive func()) (Use, error)
}

// nobody is the alive of a caller that has nobody to tell.
func nobody() {}

// openStore is the store on the disk: it opens the cache at dir, makes room by
// the head, and locks the head's agent (a failure "busy" when another has it).
func openStore(dir string, h Head, alive func()) (Store, error) {
	return nil, errNotBuilt
}
