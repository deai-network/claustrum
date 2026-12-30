package main

// The contents in packs. A file is cut every 4 MiB; a full piece has a pack of
// its own, the last or only piece of a file shares one with others. A pack is
// its pieces one after the other, packed with flate level 1, then sealed.

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
)

const (
	packSize = 4 << 20 // contents in one pack, and the longest piece
	packers  = 4       // packs that are packed and sealed at once
	keptOpen = 8       // opened packs that stay in memory
)

// indexEvery is the packs after which the index is written.
var indexEvery = 64

// deadFloor: an agent's packs may be size + size/4 + deadFloor, dead parts
// included, before its contents are filled anew; see tooDead, and Head.share.
var deadFloor int64 = 64 << 20

// loc is where a piece lies: in which pack, and where in it once unpacked.
type loc struct {
	pack   string
	off, n int
}

// packing is a pack that is being packed and sealed.
type packing struct {
	name string
	done chan packed
}

type packed struct {
	sealed []byte
	err    error
}

type openPack struct {
	name string
	data []byte
}

// packStore is the Store of one agent's folder.
type packStore struct {
	disk   *agentStore // nil: the folder alone, for tests
	agent  agentFiles
	cache  string
	owner  string // the agent's 32 hex digits
	key    []byte
	size   int64 // what the agent's contents take, as the engine knows it
	share  int64 // what they may take, dead parts included
	files  map[Sum][]Sum
	pieces map[Sum]loc
	packs  map[string]bool // those that are written
	alive  func()          // of the call that is running

	cur     []byte // the pack that short pieces go into
	curName string
	pending []packing       // in the order in which they are written
	session []string        // written by this session, the last one last
	named   map[string]bool // the packs that the last index of this session names
	written int
	dirty   bool   // the index on the disk is not what the store has
	why     string // if not "": nothing new is written
	opened  []openPack
}

// newStore reads the index and removes what it doesn't name.
func newStore(files agentFiles, cache, agent string, key []byte, size int64, alive func()) (*packStore, error) {
	s := &packStore{agent: files, cache: cache, owner: agent, key: key, size: size, alive: alive,
		share: Head{Size: size, Limit: -1}.share()}
	s.forgetAll()
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *packStore) forgetAll() {
	s.files, s.pieces, s.packs = map[Sum][]Sum{}, map[Sum]loc{}, map[string]bool{}
	s.cur, s.curName, s.session, s.named, s.opened, s.dirty = nil, "", nil, nil, nil, false
}

// refuse: from here on nothing new is written; what is there stays.
func (s *packStore) refuse(why string) {
	if why == "" {
		why = "no-room"
	}
	if s.why == "" {
		s.why = why
	}
}

// refused takes a put that found no room.
func (s *packStore) refused(err error) {
	if errors.Is(err, errDiskFull) {
		s.refuse("disk-full")
	}
	s.refuse("no-room")
}

func (s *packStore) sealedAs(kind, name string) sealContext {
	return sealContext{Kind: kind, Cache: s.cache, Agent: s.owner, Name: name}
}

func newPackName() string {
	var b [16]byte
	rand.Read(b[:]) // never fails
	return "p-" + hex.EncodeToString(b[:])
}

// has: all pieces of the file are there, written or on their way.
func (s *packStore) has(sum Sum) bool {
	parts, ok := s.files[sum]
	for _, p := range parts {
		if _, there := s.pieces[p]; !there {
			return false
		}
	}
	return ok
}

func (s *packStore) Have(sums []Sum) ([]bool, error) {
	have := make([]bool, len(sums))
	for i, sum := range sums {
		have[i] = s.has(sum)
	}
	return have, nil
}

func (s *packStore) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	s.alive = alive
	whole := sha256.New()
	r = io.TeeReader(r, whole)
	// checked: nothing follows the size bytes, and they are the file's
	checked := func() error {
		var one [1]byte
		switch n, err := io.ReadFull(r, one[:]); {
		case n > 0 || Sum(whole.Sum(nil)) != sum:
			return ErrWrong
		case err != io.EOF:
			return err
		}
		return nil
	}
	short := func(err error) error {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return ErrWrong
		}
		return err
	}
	if s.has(sum) {
		if n, err := io.CopyN(io.Discard, r, size); n != size {
			return short(err)
		}
		return checked()
	}
	if s.why != "" {
		return ErrFull
	}

	var parts []Sum
	var own []string // packs that only this file's pieces are in
	undo := func(err error) error {
		if len(own) > 0 {
			if e := s.wait(); e != nil {
				return e
			}
			for _, name := range own {
				if e := s.removePack(name); e != nil {
					return e
				}
			}
		}
		return err
	}
	for left := size; left > 0; {
		piece := make([]byte, min(left, packSize))
		if _, err := io.ReadFull(r, piece); err != nil {
			return undo(short(err))
		}
		left -= int64(len(piece))
		if left == 0 {
			// before the last piece goes into a pack that others share
			if err := checked(); err != nil {
				return undo(err)
			}
		}
		psum := Sum(sha256.Sum256(piece))
		parts = append(parts, psum)
		if _, there := s.pieces[psum]; there {
			continue
		}
		if len(piece) == packSize {
			name := newPackName()
			s.pieces[psum] = loc{name, 0, packSize}
			own = append(own, name)
			if err := s.pack(name, piece); err != nil {
				return undo(err)
			}
		} else {
			if len(s.cur)+len(piece) > packSize {
				if err := s.closePack(); err != nil {
					return undo(err)
				}
			}
			if s.curName == "" {
				s.curName = newPackName()
			}
			s.pieces[psum] = loc{s.curName, len(s.cur), len(piece)}
			s.cur = append(s.cur, piece...)
		}
		if s.why != "" {
			return undo(ErrFull)
		}
	}
	if size == 0 {
		if err := checked(); err != nil {
			return err
		}
	}
	s.files[sum], s.dirty = parts, true
	return nil
}

// pack packs and seals plain beside the caller; when packers are at work, the
// oldest is written first.
func (s *packStore) pack(name string, plain []byte) error {
	if len(s.pending) == packers {
		if err := s.writeOldest(); err != nil {
			return err
		}
	}
	p := packing{name, make(chan packed, 1)}
	key, ctx := s.key, s.sealedAs("pack", name)
	go func() {
		var out bytes.Buffer
		w, err := flate.NewWriter(&out, flate.BestSpeed)
		if err == nil {
			if _, err = w.Write(plain); err == nil {
				err = w.Close()
			}
		}
		var sealed []byte
		if err == nil {
			sealed, err = seal(key, ctx, out.Bytes())
		}
		p.done <- packed{sealed, err}
	}()
	s.pending = append(s.pending, p)
	return nil
}

// writeOldest writes the pack that has waited longest. No room is no error: the
// pieces are forgotten and the store refuses from then on.
func (s *packStore) writeOldest() error {
	p := s.pending[0]
	s.pending = s.pending[1:]
	done := <-p.done
	if done.err != nil || s.why != "" {
		s.forget(p.name)
		return done.err
	}
	if err := s.agent.put(p.name, done.sealed, s.alive); err != nil {
		s.forget(p.name)
		if errors.Is(err, ErrFull) {
			s.refused(err)
			return nil
		}
		return err
	}
	s.packs[p.name], s.dirty = true, true
	s.session = append(s.session, p.name)
	if s.written++; s.written%indexEvery == 0 {
		return s.saveIndex()
	}
	return nil
}

func (s *packStore) closePack() error {
	if s.curName == "" {
		return nil
	}
	name, plain := s.curName, s.cur
	s.cur, s.curName = nil, ""
	return s.pack(name, plain)
}

func (s *packStore) wait() error {
	for len(s.pending) > 0 {
		if err := s.writeOldest(); err != nil {
			return err
		}
	}
	return nil
}

// flush writes all that is on its way.
func (s *packStore) flush() error {
	if err := s.closePack(); err != nil {
		return err
	}
	return s.wait()
}

// forget drops what the store knows of a pack's pieces.
func (s *packStore) forget(pack string) {
	for sum, at := range s.pieces {
		if at.pack == pack {
			delete(s.pieces, sum)
		}
	}
	delete(s.packs, pack)
	s.opened = slices.DeleteFunc(s.opened, func(o openPack) bool { return o.name == pack })
	s.session = slices.DeleteFunc(s.session, func(n string) bool { return n == pack })
	s.dirty = true
}

func (s *packStore) removePack(name string) error {
	s.forget(name)
	return s.agent.remove(name, s.alive)
}

// openOne is a pack's contents; fresh: it was opened now, not kept from before.
func (s *packStore) openOne(name string) (data []byte, fresh bool, err error) {
	for i, o := range s.opened {
		if o.name == name {
			s.opened = append(slices.Delete(s.opened, i, i+1), o)
			return o.data, false, nil
		}
	}
	sealed, err := s.agent.read(name)
	if err != nil {
		return nil, false, err
	}
	plain, err := open(s.key, s.sealedAs("pack", name), sealed)
	if err != nil {
		return nil, false, err
	}
	data, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(plain)), packSize+1))
	if err != nil || len(data) > packSize {
		return nil, false, errDamaged
	}
	if len(s.opened) == keptOpen {
		s.opened = slices.Delete(s.opened, 0, 1)
	}
	s.opened = append(s.opened, openPack{name, data})
	return data, true, nil
}

// piece is a piece's bytes; a pack that doesn't give them is removed.
func (s *packStore) piece(sum Sum, alive func()) ([]byte, error) {
	at, ok := s.pieces[sum]
	if !ok {
		return nil, ErrGone
	}
	data, fresh, err := s.openOne(at.pack)
	if err != nil || at.off+at.n > len(data) || fresh && sha256.Sum256(data[at.off:at.off+at.n]) != sum {
		if err := s.removePack(at.pack); err != nil {
			return nil, err
		}
		return nil, ErrGone
	}
	if fresh {
		alive()
	}
	return data[at.off : at.off+at.n], nil
}

func (s *packStore) Read(sum Sum, alive func(), w io.Writer) error {
	s.alive = alive
	if !s.has(sum) {
		return ErrGone
	}
	parts := s.files[sum]
	for _, p := range parts {
		if !s.packs[s.pieces[p].pack] {
			if err := s.flush(); err != nil {
				return err
			}
			if !s.has(sum) {
				return ErrGone
			}
			break
		}
	}
	// all packs are opened and the whole file is checked before the first byte
	whole := sha256.New()
	for _, p := range parts {
		b, err := s.piece(p, alive)
		if err != nil {
			return err
		}
		whole.Write(b)
	}
	if Sum(whole.Sum(nil)) != sum {
		delete(s.files, sum)
		s.dirty = true
		return ErrGone
	}
	for _, p := range parts {
		b, err := s.piece(p, nobody)
		if errors.Is(err, ErrGone) {
			return errDamaged // changed since the first look; bytes are out already
		}
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return nil
}

// tooDead says whether the packs, which take so much, have too many dead parts:
// more than a quarter of size above it, or 3/8 when not all can be read again;
// or so many that what is still to come wouldn't fit below the cap.
//
// What lives in a pack is estimated: of its contents up to the last living piece,
// the part that lives. So a pack that packs very unevenly can deceive it.
func (s *packStore) tooDead(taken int64, again bool) bool {
	most := s.size / 4
	if !again {
		most = s.size/2 - s.size/8
	}
	if over := taken - deadFloor; over > s.size && over-s.size > most {
		return true
	}
	var living, all float64
	ends := map[string]int{}
	for _, at := range s.pieces {
		living += float64(at.n)
		ends[at.pack] = max(ends[at.pack], at.off+at.n)
	}
	for _, end := range ends {
		all += float64(end)
	}
	if all == 0 {
		return false
	}
	lives := int64(float64(taken) * living / all)
	over := taken + max(0, s.size-lives) - s.share
	return over > 0 && over <= taken-lives // else beginning anew doesn't help
}

func (s *packStore) Drop(keep []Sum, anew bool, alive func()) error {
	s.alive = alive
	if err := s.flush(); err != nil {
		return err
	}
	alive()
	files, pieces, named := map[Sum][]Sum{}, map[Sum]loc{}, map[string]bool{}
	for _, sum := range keep {
		if !s.has(sum) {
			continue
		}
		files[sum] = s.files[sum]
		for _, p := range files[sum] {
			pieces[p] = s.pieces[p]
			named[s.pieces[p].pack] = true
		}
	}
	if len(files) != len(s.files) {
		s.dirty = true
	}
	s.files, s.pieces = files, pieces
	// the files go before the index is written, so that it finds room
	for name := range s.packs {
		if !named[name] {
			if err := s.removePack(name); err != nil {
				return err
			}
			alive()
		}
	}
	// too much of it dead: all of it goes, and is filled anew. Not where nothing
	// new may be written.
	taken, err := s.agent.taken()
	if err != nil {
		return err
	}
	if s.why == "" && s.tooDead(taken, anew) {
		if err := s.agent.clear(alive); err != nil {
			return err
		}
		s.forgetAll()
		return nil
	}
	if s.dirty {
		return s.saveIndex()
	}
	return nil
}

func (s *packStore) Finish(alive func()) (Use, error) {
	s.alive = alive
	if s.disk != nil {
		defer s.disk.close()
	}
	if err := s.flush(); err != nil {
		return Use{}, err
	}
	if s.dirty {
		if err := s.saveIndex(); err != nil {
			return Use{}, err
		}
	}
	if err := s.agent.markUsed(alive); err != nil {
		return Use{}, err
	}
	var use Use
	if s.disk != nil {
		u, err := s.disk.use(alive)
		if err != nil {
			return Use{}, err
		}
		use = u
	}
	use.Kept, use.Why = s.why == "", s.why
	return use, nil
}

var _ Store = (*packStore)(nil)
