package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"slices"
	"strings"
)

// runLay is "lay": it writes the archive of the list to r.stdout, in the order
// of the engine's own: the folders, writable for their owner, and the links, by
// their paths; the files, those from the cache first and then what the engine
// gives; the hard links to files; and the folders once more, with their own mode.
//
// The links come early because tar makes one that leads out of the folder only
// at its end, and fails with it in a read-only folder that it has left by then.
// The same goes for each further name of a link. The name that comes first in
// this order is the link itself, which may be another one than in the list.
//
// Every file is compared with its checksum as it passes. Whatever is wrong with
// it, the archive then never gets its end, so tar fails too.
//
// A store that fails once something was asked for is no failure: the rest comes
// from the engine, and the end says that it isn't kept ("failed").
func runLay(r *run, h Head) error {
	l := &laying{r: r, gone: map[Sum]bool{}}
	list, err := r.in.list(l.alive)
	if err != nil {
		return err
	}
	if err := checkPaths(list); err != nil {
		return err
	}
	l.list = list
	if l.store, err = storeFor(r, h, l.alive); err != nil {
		return err
	}
	hasRoot := slices.ContainsFunc(list, func(e Entry) bool { return e.Path == "." })
	l.out = newTarOut(r.stdout, hasRoot)
	err = l.members()
	// also after a failure: what was given so far is kept
	use, finishErr := l.store.Finish(l.alive)
	if err != nil {
		return err
	}
	if l.lost && use.Kept {
		use.Kept, use.Why = false, "failed"
	}
	if err := l.out.flush(); err != nil {
		return err
	}
	l.end.Use = use
	var end any = l.end
	if finishErr != nil {
		end = uncountedEnd{l.end.CacheBytes, l.end.ServerBytes, l.end.Thrown, false, "failed"}
	}
	// before the archive's end: over SSH what tar prints comes after it
	if err := r.out.end(end); err != nil {
		return err
	}
	// Said is said: the exit code never speaks against the last line. All members
	// are out; when tar doesn't get the archive's end, tar itself fails.
	l.out.close()
	return nil
}

// laying is one run of "lay".
type laying struct {
	r     *run
	list  List
	store Store
	out   *tarOut
	pos   int          // the entry at work, for the signs of life
	gone  map[Sum]bool // found damaged in the cache
	lost  bool         // the store failed: it isn't asked again
	end   layEnd
}

// alive tells the engine that the work goes on. That the way back is gone shows
// at the next line that has to go out.
func (l *laying) alive() { l.r.out.at(l.pos) }

// checkPaths refuses a list that names something outside the folder, and a hard
// link to what is no file of the list.
func checkPaths(list List) error {
	kinds := make(map[string]byte, len(list))
	for _, e := range list {
		kinds[e.Path] = e.Kind
	}
	for _, e := range list {
		if clean, ok := below(e.Path); !ok || clean != e.Path {
			return badInput("the list names something that is not below the folder")
		}
		if e.Kind == 'h' && !strings.ContainsRune("flo", rune(kinds[e.Target])) {
			return badInput("a hard link in the list has no file")
		}
	}
	return nil
}

func (l *laying) members() error {
	have, err := l.have()
	if err != nil {
		return err
	}
	var kept, missing []int
	for i, e := range l.list {
		switch {
		case e.Kind == 'o', e.Kind == 'f' && !have[e.Sum]:
			missing = append(missing, i)
		case e.Kind == 'f':
			kept = append(kept, i)
		}
	}
	// asked for before anything else: the engine reads while the cache's files
	// are written
	if len(missing) > 0 {
		if err := l.r.out.want(missing); err != nil {
			return err
		}
	}
	links := map[string]int{} // by the path in the list
	for i, e := range l.list {
		if e.Kind == 'l' {
			links[e.Path] = i
		}
	}
	tree := l.tree(links)
	named := map[int]string{} // a link's position in the list: its first name here
	for _, i := range tree {
		e := l.list[i]
		switch e.Kind {
		case 'd':
			e.Mode |= 0o700
		case 'l', 'h':
			link := i
			if e.Kind == 'h' {
				link = links[e.Target]
			}
			if first, ok := named[link]; ok {
				e.Kind, e.Target = 'h', first
			} else {
				named[link] = e.Path
				e.Kind, e.Target = 'l', l.list[link].Target
			}
		}
		if err := l.plain(i, e); err != nil {
			return err
		}
	}
	var damaged []int
	foretell(l.store, l.list, kept)
	for _, i := range kept {
		there, err := l.kept(i)
		if err != nil {
			return err
		}
		if !there {
			damaged = append(damaged, i)
		}
	}
	if len(missing) > 0 {
		if err := l.given(missing); err != nil {
			return err
		}
	}
	if len(damaged) > 0 {
		if err := l.r.out.want(damaged); err != nil {
			return err
		}
		if err := l.given(damaged); err != nil {
			return err
		}
	}
	if err := l.r.out.want(nil); err != nil {
		return err
	}
	for i, e := range l.list {
		if _, toLink := links[e.Target]; e.Kind == 'h' && !toLink {
			if err := l.plain(i, e); err != nil {
				return err
			}
		}
	}
	for _, i := range tree {
		if e := l.list[i]; e.Kind == 'd' {
			if err := l.plain(i, e); err != nil {
				return err
			}
		}
	}
	return nil
}

// tree is the positions of the folders, the links and their further names, each
// after the folder it is in.
func (l *laying) tree(links map[string]int) []int {
	var at []int
	steps := map[int][]string{}
	for i, e := range l.list {
		_, toLink := links[e.Target]
		if e.Kind == 'd' || e.Kind == 'l' || e.Kind == 'h' && toLink {
			at = append(at, i)
			if e.Path != "." {
				steps[i] = strings.Split(e.Path, "/")
			}
		}
	}
	slices.SortStableFunc(at, func(a, b int) int { return slices.Compare(steps[a], steps[b]) })
	return at
}

// plain writes an entry that has no contents.
func (l *laying) plain(i int, e Entry) error {
	l.pos = i
	err := l.out.header(e, nil)
	l.alive()
	return err
}

// have asks the store for all files' contents.
func (l *laying) have() (map[Sum]bool, error) {
	var sums []Sum
	there := map[Sum]bool{}
	for _, e := range l.list {
		if _, asked := there[e.Sum]; e.Kind == 'f' && !asked {
			there[e.Sum] = false
			sums = append(sums, e.Sum)
		}
	}
	if len(sums) == 0 {
		return there, nil
	}
	have, err := l.store.Have(sums)
	if err != nil {
		return nil, err
	}
	for i, s := range sums {
		there[s] = have[i]
	}
	return there, nil
}

// kept writes a file from the cache; false: the cache doesn't give it, and
// nothing was written.
func (l *laying) kept(i int) (bool, error) {
	l.pos = i
	e := l.list[i]
	if l.lost || l.gone[e.Sum] {
		return false, nil
	}
	w := newFileOut(l, e)
	err := l.store.Read(e.Sum, l.alive, w)
	switch {
	case w.err != nil: // whatever the store made of it
		return false, w.err
	case errors.Is(err, ErrGone) && !w.begun:
		l.gone[e.Sum] = true
		l.end.Thrown++
		return false, nil
	case err != nil && !w.begun:
		l.lost = true
		return false, nil
	case err != nil:
		return false, err
	}
	l.end.CacheBytes += e.Size
	return true, w.finish()
}

// given writes what the engine gives for the entries at these positions, in the
// engine's order, and puts it into the cache.
func (l *laying) given(at []int) error {
	wanted := make(map[string]int, len(at))
	for _, i := range at {
		wanted[l.list[i].Path] = i
	}
	in := l.r.in.given(l.alive)
	z, err := gzip.NewReader(in)
	if err != nil {
		return badGiven(err)
	}
	r := tar.NewReader(z)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return badGiven(err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		i, ok := wanted[name]
		if !ok || (h.Typeflag == tar.TypeReg) != (l.list[i].Kind == 'f') {
			return badInput("something was given that wasn't asked for")
		}
		delete(wanted, name)
		l.pos = i
		if l.list[i].Kind == 'f' {
			err = l.givenFile(l.list[i], h.Size, r)
		} else {
			err = l.out.header(l.list[i], h)
		}
		if err != nil {
			return err
		}
	}
	// up to its "g", and so that gzip has compared its own checksum
	if _, err := io.Copy(io.Discard, z); err != nil {
		return badGiven(err)
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		return badGiven(err)
	}
	if len(wanted) > 0 {
		return badInput("something that was asked for wasn't given")
	}
	return nil
}

func (l *laying) givenFile(e Entry, size int64, r io.Reader) error {
	if size != e.Size {
		return errOther
	}
	through := &passing{r: r, w: newFileOut(l, e)}
	if !l.lost {
		err := l.store.Write(e.Sum, e.Size, l.alive, through)
		// when it is the file that is wrong, that shows below
		l.lost = err != nil && !errors.Is(err, ErrFull)
	}
	if through.err == nil {
		// what the store had no use for, or didn't get
		_, through.err = io.Copy(io.Discard, through)
	}
	if through.w.err != nil {
		return through.w.err
	}
	if through.err != nil && through.err != io.EOF {
		return badGiven(through.err)
	}
	if err := through.w.finish(); err != nil {
		return err
	}
	l.end.ServerBytes += e.Size
	return nil
}

// badGiven is the failure of reading what was given.
func badGiven(err error) error {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	return badInput("what was given is no whole archive")
}

// errOther: contents that aren't what the list says.
var errOther = gaveUp("damaged", "a file is not the one in the list")

// fileOut writes one file into the archive. The header goes out with the first
// byte, so a file that can't be opened leaves nothing.
type fileOut struct {
	l     *laying
	e     Entry
	left  int64
	sum   hash.Hash
	begun bool
	err   error // the first one
}

func newFileOut(l *laying, e Entry) *fileOut {
	return &fileOut{l: l, e: e, left: e.Size, sum: sha256.New()}
}

func (w *fileOut) begin() error {
	if !w.begun && w.err == nil {
		w.begun = true
		w.err = w.l.out.header(w.e, nil)
	}
	return w.err
}

func (w *fileOut) Write(b []byte) (int, error) {
	if w.begin() != nil {
		return 0, w.err
	}
	if w.left -= int64(len(b)); w.left < 0 {
		w.err = errOther
		return 0, w.err
	}
	w.sum.Write(b)
	n, err := w.l.out.Write(b)
	w.err = err
	w.l.alive()
	return n, err
}

// finish says whether the file was the list's.
func (w *fileOut) finish() error {
	if w.begin() != nil {
		return w.err
	}
	if w.left != 0 || Sum(w.sum.Sum(nil)) != w.e.Sum {
		return errOther
	}
	return nil
}

// passing gives what it reads from r also to w.
type passing struct {
	r   io.Reader
	w   *fileOut
	err error // the first one of either, io.EOF too
}

func (p *passing) Read(b []byte) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	n, err := p.r.Read(b)
	if n > 0 {
		if _, werr := p.w.Write(b[:n]); werr != nil {
			n, err = 0, werr
		}
	}
	p.err = err
	return n, err
}
