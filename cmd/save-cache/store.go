package main

import (
	"errors"
	"io"
	"time"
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
	Why    string `json:"why"`    // if not: "too-large", "no-room", "disk-full" or "failed"; else ""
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
	// Drop removes everything of this agent that keep doesn't name, and all of it
	// when what stays has too many dead parts. anew: the caller can write all of
	// keep again; if not, more of them are too many.
	Drop(keep []Sum, anew bool, alive func()) error
	// Finish ends the session with the store: nothing is called after it. Kept
	// and Why of its Use are the store's (the numbers are cache.use's).
	Finish(alive func()) (Use, error)
}

// nobody is the alive of a caller that has nobody to tell.
func nobody() {}

// openStore is the store on the disk: it opens the cache at dir, makes room by
// the head, and locks the head's agent (a failure "busy" when another has it).
func openStore(dir string, h Head, alive func()) (Store, error) {
	d, err := storeDisk(dir, h, alive)
	if err != nil {
		return nil, err
	}
	s, err := d.open(h, alive)
	if err != nil {
		d.close()
		return nil, err
	}
	return s, nil
}

// agentWait is how long a session waits for another one to let the agent's
// lock go. It is short: going on without the cache costs time only.
var agentWait = 2 * time.Second

// agentStore is what the store needs of the disk.
type agentStore struct {
	files agentFiles // of the agent, whose lock is held
	cache string     // the cache's name
	room  Use        // what making room said: whether the agent is to be kept
	use   func(alive func()) (Use, error)
	close func()
}

// storeDisk opens the disk under openStore; tests put memFiles here.
var storeDisk = func(dir string, h Head, alive func()) (*agentStore, error) {
	c, err := openCache(dir, h)
	if err != nil {
		return nil, err
	}
	room, err := c.makeRoom(alive)
	var a *agentDir
	if err == nil {
		a, err = c.lockAgent(agentWait, alive)
	}
	if err != nil {
		c.close()
		return nil, err
	}
	closeBoth := func() { a.close(); c.close() }
	return &agentStore{files: a, cache: c.name(), room: room, use: c.use, close: closeBoth}, nil
}

// open makes the store of the head's agent on this disk.
func (d *agentStore) open(h Head, alive func()) (*packStore, error) {
	// larger than the whole cache: nothing of it stays
	if d.room.Why == "too-large" {
		if err := d.files.clear(alive); err != nil {
			return nil, err
		}
	}
	s, err := newStore(d.files, d.cache, h.Agent, h.Key, h.Size, alive)
	if err != nil {
		return nil, err
	}
	s.disk, s.share = d, h.share()
	if !d.room.Kept {
		s.refuse(d.room.Why)
	}
	// also a session that is killed has used the agent
	if err := d.files.markUsed(alive); err != nil {
		return nil, err
	}
	return s, nil
}
