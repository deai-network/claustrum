package main

import (
	"errors"
	"io"
	"path"
	"slices"

	"golang.org/x/sys/unix"
)

// runFill is "fill": one list from r.in.list for each of h.Parts, in their
// order, read below r.folder; its one line is r.out.end(fillEnd{…}). The store
// is storeFor(r, h, alive).
func runFill(r *run, h Head) error {
	// every list is read and judged before the store is touched
	lists := make([]List, len(h.Parts))
	var named []Sum // what some list names, each once
	seen := map[Sum]bool{}
	awake := map[Sum]bool{} // named by a part that can be read
	for i := range lists {
		l, err := r.in.list(nobody)
		if err != nil {
			return err
		}
		for j, e := range l {
			p, ok := below(e.Path)
			if !ok {
				return badInput("the list names a path outside its folder")
			}
			l[j].Path = p
			if e.Kind == 'f' && h.Parts[i].At != nil {
				awake[e.Sum] = true
			}
			if e.Kind == 'f' && !seen[e.Sum] {
				seen[e.Sum] = true
				named = append(named, e.Sum)
			}
		}
		lists[i] = l
	}
	root, err := openFolder(r.folder)
	if err != nil {
		return ioFailed("cannot open the folder", err)
	}
	defer unix.Close(root)
	// one line is all that "fill" says, so it has no sign of life to give while
	// room is made or a lock is waited for
	alive := nobody
	store, err := storeFor(r, h, alive)
	if err != nil {
		return err
	}
	// contents that only a member that sleeps has can't be read again: they are
	// spared for longer
	var asleep []Sum
	for _, sum := range named {
		if !awake[sum] {
			asleep = append(asleep, sum)
		}
	}
	there, err := store.Have(asleep)
	if err != nil {
		return err
	}
	anew := !slices.Contains(there, true)
	// what no list names goes first: the save is committed, and an agent that
	// rewrote much needs no room for old and new together
	if err := store.Drop(named, anew, alive); err != nil {
		return err
	}
	there, err = store.Have(named)
	if err != nil {
		return err
	}
	have := make(map[Sum]bool, len(named))
	for i, sum := range named {
		have[sum] = there[i]
	}
	var end fillEnd
	if err := fillParts(store, alive, root, h.Parts, lists, have, &end.ReadBytes); err != nil && !errors.Is(err, ErrFull) {
		return err
	}
	if end.Use, err = store.Finish(alive); err != nil {
		return err
	}
	return r.out.end(end)
}

// fillParts gives the store the files that it doesn't have, and adds to read
// what was read for it. A member that sleeps (At nil) isn't read. The first
// ErrFull ends it: what is stored stays.
func fillParts(store Store, alive func(), root int, parts []Part, lists []List, have map[Sum]bool, read *int64) error {
	for i, part := range parts {
		if part.At == nil {
			continue
		}
		for _, e := range lists[i] {
			if e.Kind != 'f' || have[e.Sum] {
				continue
			}
			f, ok := openBelow(root, path.Join(*part.At, e.Path), e.Size)
			if !ok {
				continue
			}
			err := store.Write(e.Sum, e.Size, alive, &counted{io.LimitReader(f, e.Size), read})
			f.Close()
			switch {
			case errors.Is(err, ErrWrong): // the file isn't what the save has
			case err != nil:
				return err
			default:
				have[e.Sum] = true
			}
		}
	}
	return nil
}

// counted is a file as the store reads it. A file that cannot be read on ends
// there: the store finds that it doesn't have its checksum.
type counted struct {
	r io.Reader
	n *int64
}

func (c *counted) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	*c.n += int64(n)
	if err != nil {
		err = io.EOF
	}
	return n, err
}
