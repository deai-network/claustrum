package main

// The cache's folder on the disk: who may write when, how much, and what goes
// when there is no room.
//
// Two kinds of locks, both flock, so that a process that ends, however it
// ends, holds none:
//
//   - the cache's (<cache>/lock): whoever adds, renames or removes anything
//     below the folder has it for that moment, from the count to the last
//     change. So what was counted is still true when it is written.
//   - an agent's (<cache>/<agent>/lock): a session with that agent has it from
//     its beginning to its end.
//
// The order: with an agent's lock the cache's may be waited for. With the
// cache's an agent's is only tried, never waited for. So nobody waits in a ring.
//
// What a kill leaves, at each point:
//
//   - "n-…", in full or not: a file that wasn't renamed yet. It counts, and the
//     agent's next session removes it (see agentFiles.names).
//   - "p-…" that no index names: the same.
//   - "x-…": an agent that was being removed. It counts, and whoever next has
//     the cache's lock to make room or to write removes it first.
//   - an agent's folder without "lock" or "used", a cache's without "lock":
//     made when next needed.

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var (
	// errBusy: another session holds the agent's lock.
	errBusy = noCache("busy", "another session is using this agent's cache")
	// errRemoved: the cache, or the agent in it, was removed while this session
	// worked there. It is never made anew by the session that finds this.
	errRemoved = gaveUp("io", "the cache was removed meanwhile")

	errCacheHeld = gaveUp("busy", "the cache is being changed by another session for too long")
	errNotOurs   = noCache("not-ours", "the cache's folder is a link or not this account's own")
)

// The two kinds of ErrFull, so that Use.Why can tell them apart.
var (
	errNoRoom   = fmt.Errorf("%w: the limit is reached", ErrFull) // "no-room"
	errDiskFull = fmt.Errorf("%w: the disk is too full", ErrFull) // "disk-full"
)

// What the system says and does, and the waits; tests set them.
var (
	statfs    = unix.Fstatfs
	blocksOf  = func(st *unix.Stat_t) int64 { return st.Blocks }
	deviceOf  = deviceOfPath
	ownUser   = os.Geteuid
	ownerOf   = func(st *unix.Stat_t) int { return int(st.Uid) }
	fallocate = unix.Fallocate
	flock     = unix.Flock
	writeTo   = unix.Write
	renameAt  = unix.Renameat
	unlinkAt  = unix.Unlinkat

	cacheWait  = 2 * time.Minute // for the cache's lock
	aliveEvery = time.Second     // signs of life come no closer than this

	// settled is how long ago something must have changed before a count of it is
	// believed later: a folder's time doesn't tell two changes within one tick of
	// the clock apart, and some file systems tell the blocks late.
	settled = time.Minute
)

const (
	lockName = "lock"
	usedName = "used"

	openDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

// cache is one environment's folder, …/optio-save-cache/<32 hex>. It holds the
// folder itself, not its path: when it is removed, and also when another one is
// made in its place, this one is at its end (errRemoved).
type cache struct {
	dir  string
	head Head
	fd   int

	mu sync.Mutex // for budget and known; held with the cache's lock
	// budget is what this session may still add to the disk, so that a folder
	// that comes finds its room; -1: only Head.Free counts.
	budget int64
	known  map[string]tally // by the agent's name: what the last count found
}

// tally is what an agent's folder took when it was looked at. Everybody changes
// a folder with the cache's lock and by new names only, and that shows in the
// folder's own times. So under the lock it still holds while they stand.
type tally struct {
	folder stamp
	whole  bool // bytes holds while the folder's stamp stands
	bytes  int64
	// packs are those that lie there for long, and some that are gone by now: a
	// pack never changes, and its name never comes again.
	packs map[string]int64
}

// stamp is which folder it is and when it last changed.
type stamp struct {
	dev, ino     uint64
	mtime, ctime unix.Timespec
}

func stampOf(st *unix.Stat_t) stamp { return stamp{uint64(st.Dev), st.Ino, st.Mtim, st.Ctim} }

// isSettled: the last change is long enough ago; one from the future isn't.
func isSettled(st *unix.Stat_t) bool { return time.Since(time.Unix(st.Mtim.Unix())) >= settled }

// name is the cache's 32 hex digits, as they are sealed into every file.
func (c *cache) name() string { return filepath.Base(c.dir) }

// openCache opens the cache's folder, and makes it when it isn't there.
func openCache(dir string, h Head) (*cache, error) {
	// another may delete the cache between two steps: then once more
	for range 100 {
		above, fd, err := openCacheFolder(dir, true)
		if err == nil {
			unix.Close(above)
			var lock int
			if lock, err = openLock(fd, true); err == nil {
				unix.Close(lock)
				return &cache{dir: dir, head: h, fd: fd, budget: -1}, nil
			}
			unix.Close(fd)
		}
		if !errors.Is(err, unix.ENOENT) {
			return nil, notHere("cannot open the cache's folder", err)
		}
	}
	return nil, notHere("cannot make the cache's folder", unix.ENOENT)
}

// close lets the folder go; no lock is held by it.
func (c *cache) close() {
	if c.fd >= 0 {
		unix.Close(c.fd)
	}
	c.fd = -1
}

// notHere is why there can be no cache here.
func notHere(what string, err error) error {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	f = ioFailed(what, err)
	f.exit = exitNoCache
	return f
}

// openCacheFolder opens the cache's folder and the one above it, making them if
// told to; ENOENT when one is missing. The account's cache folder, the folder
// of all caches and the cache's own must each be the account's and no link.
func openCacheFolder(dir string, create bool) (above, fd int, err error) {
	all := filepath.Dir(dir)
	accounts := filepath.Dir(all)
	above, err = unix.Open(filepath.Dir(accounts), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if create && err == unix.ENOENT {
			err = notHere("the account's home is missing", err)
		}
		return -1, -1, err
	}
	for i, name := range []string{filepath.Base(accounts), filepath.Base(all), filepath.Base(dir)} {
		fd, err = openOwn(above, name, create, i > 0)
		if err != nil {
			unix.Close(above)
			return -1, -1, err
		}
		if i < 2 {
			unix.Close(above)
			above = fd
		}
	}
	return above, fd, nil
}

// openOwn opens a folder that has to be the account's own and no link, made if
// told to; closed: with mode 0700, put back when it has another.
func openOwn(at int, name string, create, closed bool) (int, error) {
	fd, err := unix.Openat(at, name, openDir, 0)
	if err == unix.EACCES && closed && unbar(at, name, unix.S_IFDIR) {
		fd, err = unix.Openat(at, name, openDir, 0)
	}
	if err == unix.ENOENT && create {
		if err = unix.Mkdirat(at, name, 0o700); err != nil && err != unix.EEXIST {
			return -1, err
		}
		fd, err = unix.Openat(at, name, openDir, 0)
	}
	var st unix.Stat_t
	switch err {
	case nil:
		err = unix.Fstat(fd, &st)
	case unix.ELOOP, unix.ENOTDIR:
		return -1, errNotOurs
	case unix.EACCES:
		if unix.Fstatat(at, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && ownerOf(&st) != ownUser() {
			return -1, errNotOurs
		}
		return -1, err
	default:
		return -1, err
	}
	if err == nil && ownerOf(&st) != ownUser() {
		err = errNotOurs
	}
	if err == nil && closed && st.Mode&0o777 != 0o700 {
		err = unix.Fchmod(fd, 0o700)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// unbar gives what can't be opened the program's own mode, when it is this
// account's own and of this kind: a folder (S_IFDIR), or a plain file (S_IFREG)
// that has no other name. It says whether it did. What it looks at is what it
// changes, also when something else is put in its place meanwhile.
func unbar(at int, name string, kind uint32) bool {
	fd, err := unix.Openat(at, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != kind || ownerOf(&st) != ownUser() {
		return false
	}
	mode := uint32(0o700)
	if kind == unix.S_IFREG {
		if st.Nlink != 1 {
			return false
		}
		mode = 0o600
	}
	// fchmod takes no descriptor of O_PATH; this name leads to the same thing
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), mode) == nil
}

// setBack gives an open folder of the program mode 0700 again. Whoever may not
// look into the cache may still be able to change a folder's mode. Where it
// can't be done, what comes next fails as it would have.
func setBack(fd int) {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil && st.Mode&0o777 != 0o700 && ownerOf(&st) == ownUser() {
		unix.Fchmod(fd, 0o700)
	}
}

// isMade says whether the program gives a folder in the cache such a name: an
// agent's, or that of one that is being removed.
func isMade(name string) bool { return isHex32(name) || strings.HasPrefix(name, "x-") }

// openBelowCache opens a folder in the cache, whoever's it is; one that the
// program made has mode 0700 then.
func openBelowCache(dir int, name string) (int, error) {
	fd, err := unix.Openat(dir, name, openDir, 0)
	if !isMade(name) {
		return fd, err
	}
	if err == unix.EACCES && unbar(dir, name, unix.S_IFDIR) {
		fd, err = unix.Openat(dir, name, openDir, 0)
	}
	if err == nil {
		setBack(fd)
	}
	return fd, err
}

// openFile opens a file of the program, no link; one that its mode keeps closed
// gets mode 0600 again, once.
func openFile(dir int, name string, flags int) (int, error) {
	flags |= unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(dir, name, flags, 0o600)
	if err == unix.EACCES && unbar(dir, name, unix.S_IFREG) {
		fd, err = unix.Openat(dir, name, flags, 0o600)
	}
	return fd, err
}

func openLock(dir int, create bool) (int, error) {
	flags := unix.O_RDWR
	if create {
		flags |= unix.O_CREAT
	}
	fd, err := openFile(dir, lockName, flags)
	if err == unix.ELOOP {
		err = errNotOurs
	}
	return fd, err
}

// tryLock takes the lock of an open file: false when another has it.
func tryLock(fd int) (bool, error) {
	for {
		switch err := flock(fd, unix.LOCK_EX|unix.LOCK_NB); err {
		case nil:
			return true, nil
		case unix.EINTR:
		case unix.EWOULDBLOCK:
			return false, nil
		default:
			return false, noCache("no-lock", "the disk of the cache's folder knows no locks")
		}
	}
}

// isAt says whether the open file fd is the one that lies at name.
func isAt(fd, dir int, name string) bool {
	var mine, there unix.Stat_t
	return unix.Fstat(fd, &mine) == nil && unix.Fstatat(dir, name, &there, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		mine.Dev == there.Dev && mine.Ino == there.Ino
}

// lock takes the cache's lock and gives the descriptor that holds it. The file
// may have been removed between the opening and the lock, so it is looked for
// again: a lock counts only for the file that is there.
func (c *cache) lock(create bool, alive func()) (int, error) {
	setBack(c.fd)
	pause := time.Millisecond
	for end := time.Now().Add(cacheWait); ; {
		fd, err := openLock(c.fd, create)
		if err == unix.ENOENT {
			return -1, errRemoved
		} else if err != nil {
			return -1, notHere("cannot open the cache's lock", err)
		}
		for {
			got, err := tryLock(fd)
			if err == nil && got && isAt(fd, c.fd, lockName) {
				return fd, nil
			}
			if err != nil || got {
				unix.Close(fd)
				if err != nil {
					return -1, err
				}
				break // of a file that is gone: the one that is there now
			}
			if time.Now().After(end) {
				unix.Close(fd)
				return -1, errCacheHeld
			}
			alive()
			time.Sleep(pause)
			pause = min(pause*2, 16*time.Millisecond)
		}
	}
}

// locked runs do with the cache's lock.
func (c *cache) locked(alive func(), do func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := c.lock(false, alive)
	if err != nil {
		return err
	}
	defer unix.Close(lock)
	return do()
}

// paced is alive at most once in aliveEvery. It is called from the work.
func paced(alive func()) func() {
	var last time.Time
	return func() {
		if now := time.Now(); last.IsZero() || now.Sub(last) >= aliveEvery {
			last = now
			alive()
		}
	}
}

// lockAgent makes the folder of the head's agent and takes its lock, waiting
// no longer than wait: errBusy. alive as in Store. Room is made before it, not after: makeRoom
// leaves an agent alone whose lock is held, this session's too.
func (c *cache) lockAgent(wait time.Duration, alive func()) (*agentDir, error) {
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		var a *agentDir
		// with the cache's lock nobody removes the folder between two steps
		err := c.locked(alive, func() (err error) {
			a, err = c.tryAgent()
			return err
		})
		if err != errBusy {
			return a, err
		}
		if !time.Now().Before(end) {
			return nil, errBusy
		}
		alive()
	}
}

func (c *cache) tryAgent() (*agentDir, error) {
	fd, err := openOwn(c.fd, c.head.Agent, true, true)
	if err != nil {
		return nil, notHere("cannot open the agent's folder", err)
	}
	a := &agentDir{c: c, fd: fd, lock: -1}
	if a.lock, err = openLock(fd, true); err == nil {
		var got bool
		if got, err = tryLock(a.lock); err == nil && !got {
			err = errBusy
		}
	}
	if err == nil {
		err = makeUsed(fd)
	}
	if err != nil {
		a.close()
		return nil, notHere("cannot lock the agent's folder", err)
	}
	return a, nil
}

func makeUsed(dir int) error {
	fd, err := openFile(dir, usedName, unix.O_WRONLY|unix.O_CREAT)
	if err == nil {
		unix.Close(fd)
	}
	return err
}

// census is what a count found.
type census struct {
	total  int64
	agents []diskUse
}

type diskUse struct {
	name  string
	bytes int64
	used  int64 // ns; 0: not known, the longest unused
}

func (n census) of(agent string) int64 {
	for _, a := range n.agents {
		if a.name == agent {
			return a.bytes
		}
	}
	return 0
}

func (n census) use() Use {
	u := Use{Used: n.total}
	for _, a := range n.agents {
		if a.bytes > 0 {
			u.Agents++
		}
	}
	return u
}

// others are the agents but this one, the longest unused first.
func (n census) others(agent string) []diskUse {
	list := slices.DeleteFunc(slices.Clone(n.agents), func(a diskUse) bool { return a.name == agent })
	slices.SortFunc(list, func(a, b diskUse) int { return cmp.Or(cmp.Compare(a.used, b.used), cmp.Compare(a.name, b.name)) })
	return list
}

// count looks what lies in the cache; what this session knows and still holds
// isn't looked at again. finish: agents that are half removed are removed first.
// Called with the cache's lock.
func (c *cache) count(finish bool, alive func()) (census, error) {
	var n census
	names, err := namesIn(c.fd)
	if err != nil {
		return n, ioFailed("cannot read the cache's folder", err)
	}
	known := make(map[string]tally, len(names)) // who is gone is forgotten
	for _, name := range names {
		alive()
		if finish && strings.HasPrefix(name, "x-") {
			removeTree(c.fd, name, alive) // what can't be removed is counted
		}
		var bytes int64
		var isDir bool
		if isHex32(name) {
			known[name], isDir, err = c.agentTakes(name)
			bytes = known[name].bytes
		} else {
			bytes, isDir, err = takenBy(c.fd, name)
		}
		if err != nil {
			return n, ioFailed("cannot count what the cache takes", err)
		}
		n.total += bytes
		if isDir && isHex32(name) {
			a := diskUse{name: name, bytes: bytes}
			var st unix.Stat_t
			if unix.Fstatat(c.fd, name+"/"+usedName, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
				a.used = st.Mtim.Nano()
			}
			n.agents = append(n.agents, a)
		}
	}
	c.known = known
	return n, nil
}

// agentTakes is takenBy for what bears an agent's name.
func (c *cache) agentTakes(name string) (now tally, isDir bool, err error) {
	fd, err := openBelowCache(c.fd, name)
	if err == unix.ENOTDIR || err == unix.ELOOP {
		now.bytes, isDir, err = takenBy(c.fd, name)
		return now, isDir, err
	} else if err != nil {
		return now, false, unlessGone(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return now, true, err
	}
	before := c.known[name]
	now.folder = stampOf(&st)
	if before.whole && before.folder == now.folder {
		return before, true, nil
	}
	names, err := namesIn(fd)
	if err != nil {
		return now, true, unlessGone(err)
	}
	now.whole, now.packs = isSettled(&st), before.packs
	if now.packs == nil {
		now.packs = map[string]int64{}
	}
	for _, n := range names {
		bytes, isKnown := now.packs[n]
		if !isKnown {
			err := unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW)
			switch {
			case err == unix.ENOENT:
				continue
			case err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR:
				// none that the program made; what changes in it doesn't show here
				now.whole = false
				bytes, _, err = takenBy(fd, n)
			case err == nil:
				bytes = takes(&st)
				if strings.HasPrefix(n, "p-") && isSettled(&st) {
					now.packs[n] = bytes
				}
			}
			if err != nil {
				return now, true, err
			}
		}
		now.bytes += bytes
	}
	return now, true, nil
}

// namesIn lists an open folder.
func namesIn(dir int) ([]string, error) {
	fd, err := unix.Openat(dir, ".", openDir, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "folder")
	defer f.Close()
	return f.Readdirnames(-1)
}

// takes is what a file takes on the disk: some file systems tell the blocks
// only seconds after the writing.
func takes(st *unix.Stat_t) int64 { return max(blocksOf(st)*512, onDisk(st.Size)) }

// onDisk is a size rounded up to 4 KiB.
func onDisk(size int64) int64 { return (size + 4095) &^ 4095 }

// takenBy is what the files at and below name take; what is gone takes nothing.
func takenBy(dir int, name string) (sum int64, isDir bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, false, unlessGone(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return takes(&st), false, nil
	}
	err = within(dir, name, func(fd int, names []string) error {
		for _, n := range names {
			bytes, _, err := takenBy(fd, n)
			if err != nil {
				return err
			}
			sum += bytes
		}
		return nil
	})
	return sum, true, unlessGone(err)
}

func unlessGone(err error) error {
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func within(dir int, name string, do func(fd int, names []string) error) error {
	fd, err := openBelowCache(dir, name)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	names, err := namesIn(fd)
	if err != nil {
		return err
	}
	return do(fd, names)
}

// removeTree removes what is at name, following no link.
func removeTree(dir int, name string, alive func()) error {
	alive()
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return unlessGone(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unlessGone(unlinkAt(dir, name, 0))
	}
	err := within(dir, name, func(fd int, names []string) error {
		var first error
		for _, n := range names {
			if err := removeTree(fd, n, alive); err != nil && first == nil {
				first = err
			}
		}
		return first
	})
	if err != nil {
		return unlessGone(err)
	}
	return unlessGone(unlinkAt(dir, name, unix.AT_REMOVEDIR))
}

// removeAgent removes an agent whole. The new name first: a kill in the middle
// leaves no agent with a part of its contents. Called with the cache's lock.
func (c *cache) removeAgent(name string, alive func()) error {
	gone := "x-" + random()
	if err := renameAt(c.fd, name, c.fd, gone); err != nil {
		return unlessGone(err)
	}
	return removeTree(c.fd, gone, alive)
}

func random() string {
	b := make([]byte, 16)
	rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// evict removes agents in the order given, those whose lock is held left out,
// until missing bytes are free, and gives the bytes. Not partly: when all of
// them together aren't enough, none goes. Called with the cache's lock.
func (c *cache) evict(agents []diskUse, missing int64, partly bool, alive func()) (freed int64) {
	type held struct {
		diskUse
		lock int
	}
	var going []held
	remove := func(h held) {
		if c.removeAgent(h.name, alive) == nil {
			freed += h.bytes
		}
	}
	defer func() {
		for _, h := range going {
			unix.Close(h.lock)
		}
	}()
	var found int64
	for _, a := range agents {
		if found >= missing {
			break
		}
		lock, ok := c.tryOther(a.name)
		if !ok {
			continue
		}
		if h := (held{a, lock}); partly {
			before := freed
			remove(h)
			unix.Close(lock)
			found += freed - before
		} else {
			going = append(going, h)
			found += a.bytes
		}
	}
	if found >= missing {
		for _, h := range going {
			remove(h)
		}
	}
	return freed
}

// tryOther takes the lock of an agent that is to go.
func (c *cache) tryOther(agent string) (lock int, ok bool) {
	dir, err := openBelowCache(c.fd, agent)
	if err != nil {
		return -1, false
	}
	defer unix.Close(dir)
	if lock, err = openLock(dir, true); err != nil {
		return -1, false
	}
	if got, err := tryLock(lock); err != nil || !got {
		unix.Close(lock)
		return -1, false
	}
	return lock, true
}

// verdict says whether the head's agent can be kept at all, before others are
// touched for it: "" or why not.
func (h Head) verdict() string {
	switch {
	case h.Limit >= 0 && h.Size > h.Limit:
		return "too-large"
	case h.Most >= 0 && h.Size > h.Most:
		return "no-room"
	}
	return ""
}

// share is what the head's agent may take, dead parts of its packs included.
func (h Head) share() int64 {
	share := int64(math.MaxInt64)
	if h.Size < math.MaxInt64/2 {
		share = h.Size + h.Size/2 + deadFloor
	}
	if h.Limit >= 0 {
		share = min(share, h.Limit)
	}
	return share
}

// free is what an account without special rights may still write on the disk.
func (c *cache) free() (int64, error) {
	var st unix.Statfs_t
	if err := statfs(c.fd, &st); err != nil {
		return 0, ioFailed("cannot see how full the disk is", err)
	}
	unit := st.Frsize
	if unit == 0 {
		unit = st.Bsize
	}
	if st.Bavail > math.MaxInt64/uint64(max(unit, 1)) {
		return math.MaxInt64, nil
	}
	return int64(st.Bavail) * int64(unit), nil
}

// minus is a - b for b of 0 or more, held above what has no negative.
func minus(a, b int64) int64 { return max(a, b-math.MaxInt64) - b }

// deviceOfPath is the disk of a path that need not be there yet.
func deviceOfPath(path string) (uint64, error) {
	for {
		var st unix.Stat_t
		err := unix.Stat(path, &st)
		if err == nil {
			return uint64(st.Dev), nil
		}
		if above := filepath.Dir(path); (err == unix.ENOENT || err == unix.ENOTDIR) && above != path {
			path = above
			continue
		}
		return 0, err
	}
}

// needsHere says whether the head's need is for the cache's own disk.
func (c *cache) needsHere() (bool, error) {
	if c.head.Need == 0 || c.head.For == "" {
		return false, nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(c.fd, &st); err != nil {
		return false, ioFailed("cannot look at the cache's folder", err)
	}
	disk, err := deviceOf(c.head.For)
	if err != nil {
		return false, ioFailed("cannot find the disk of the folder that comes", err)
	}
	return disk == uint64(st.Dev), nil
}

// makeRoom does what the head asks for before anything is written; "trim" is
// this alone. The answer's Kept and Why say whether the head's agent is to be
// kept. alive as in Store. It is only for making room: use counts.
//
// The head's own agent goes when it is above the size that somebody set, also
// where SpareOwn is true: that limit holds always. SpareOwn is against Most and
// Need.
func (c *cache) makeRoom(alive func()) (use Use, err error) {
	alive = paced(alive)
	err = c.locked(alive, func() error {
		h := c.head
		now, err := c.count(true, alive)
		if err != nil {
			return err
		}
		here, err := c.needsHere()
		if err != nil {
			return err
		}
		// Measured once: some file systems tell only seconds later what a
		// removal freed, and then everybody would go.
		var free int64
		if here {
			if free, err = c.free(); err != nil {
				return err
			}
		}
		total := now.total
		count := func(freed int64) { total -= freed; free += freed }
		missing := func() int64 {
			var n int64
			if most := h.allowed(); most >= 0 {
				n = max(n, total-most)
			}
			if here {
				n = max(n, -minus(minus(free, h.Free), h.Need))
			}
			return n
		}

		others := now.others(h.Agent)
		if h.Living != nil {
			unknown := slices.DeleteFunc(slices.Clone(others), func(a diskUse) bool { return slices.Contains(h.Living, a.name) })
			others = slices.DeleteFunc(others, func(a diskUse) bool { return !slices.Contains(h.Living, a.name) })
			count(c.evict(unknown, math.MaxInt64, true, alive))
		}
		why := h.verdict()
		own := slices.DeleteFunc(slices.Clone(now.agents), func(a diskUse) bool { return a.name != h.Agent })
		if why == "too-large" {
			count(c.evict(own, math.MaxInt64, true, alive))
			own = nil
		}
		count(c.evict(others, missing(), true, alive))
		if missing() > 0 && (!h.SpareOwn || h.Limit >= 0 && total > h.Limit) {
			if freed := c.evict(own, 1, true, alive); freed > 0 {
				count(freed)
				// one that was above the size set, and needs less, may be filled anew
				if why == "" && !h.SpareOwn {
					why = "no-room"
				}
			}
		}
		c.budget = -1
		if here {
			c.budget = max(0, minus(minus(free, h.Free), h.Need))
		}
		if now, err = c.count(false, alive); err != nil {
			return err
		}
		use = now.use()
		use.Kept, use.Why = why == "", why
		return nil
	})
	return use, err
}

// use counts what the cache takes and how many agents are in it, all of it anew,
// and removes nothing. Kept and Why are the caller's to fill in.
func (c *cache) use(alive func()) (use Use, err error) {
	alive = paced(alive)
	err = c.locked(alive, func() error {
		c.known = nil
		now, err := c.count(false, alive)
		use = now.use()
		return err
	})
	return use, err
}

// deleteCache removes the cache's folder with all that is in it, also under
// the hands of sessions that work there: they find it gone (errRemoved).
func deleteCache(dir string) error {
	for {
		above, fd, err := openCacheFolder(dir, false)
		if err == unix.ENOENT {
			return nil
		} else if err != nil {
			return notHere("cannot open the cache's folder", err)
		}
		c := &cache{dir: dir, fd: fd}
		gone, err := c.deleteFrom(above)
		c.close()
		unix.Close(above)
		if gone || err != nil {
			return err
		}
	}
}

// deleteFrom is one try: false when another made something new in the folder,
// or deleted it, meanwhile.
func (c *cache) deleteFrom(above int) (gone bool, err error) {
	lock, err := c.lock(true, nobody) // a kill may have left the folder without it
	if err == errRemoved {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer unix.Close(lock)
	names, err := namesIn(c.fd)
	if err != nil {
		return false, ioFailed("cannot read the cache's folder", err)
	}
	for _, name := range names {
		switch {
		case name == lockName:
			continue
		case isHex32(name):
			err = c.removeAgent(name, nobody)
		default:
			err = removeTree(c.fd, name, nobody)
		}
		if err != nil {
			return false, ioFailed("cannot remove the cache", err)
		}
	}
	// The lock's file goes last. From here on whoever waited for it finds none.
	if err := unlinkAt(c.fd, lockName, 0); err != nil {
		return false, ioFailed("cannot remove the cache", err)
	}
	switch err := unlinkAt(above, c.name(), unix.AT_REMOVEDIR); err {
	case nil, unix.ENOENT:
		return true, nil
	case unix.ENOTEMPTY, unix.EEXIST:
		return false, nil
	default:
		return false, ioFailed("cannot remove the cache", err)
	}
}

// agentFiles is what the store does with the folder of the agent whose lock it
// holds. A name is that of a file in that folder: "index" or "p-<32 hex>".
type agentFiles interface {
	// put writes a file in full under another name and renames it, within the
	// limit: errNoRoom, errDiskFull. alive as in Store, here and below.
	put(name string, data []byte, alive func()) error
	// read gives a file's bytes: fs.ErrNotExist.
	read(name string) ([]byte, error)
	// names lists the files, what a killed writer left too, but not "lock" and
	// "used".
	names() ([]string, error)
	remove(name string, alive func()) error
	// taken is what this agent's files take on the disk: for each the larger of
	// its blocks and its size rounded up to 4 KiB.
	taken() (int64, error)
	// markUsed sets the time of the last use.
	markUsed(alive func()) error
	// clear removes all the agent's contents; the lock stays held.
	clear(alive func()) error
}

// agentDir is the folder of one agent, locked. Its methods may be called from
// several goroutines, but close.
type agentDir struct {
	c        *cache
	fd, lock int
}

// changing runs do with the cache's lock, when this folder is still the
// agent's: errRemoved.
func (a *agentDir) changing(alive func(), do func() error) error {
	return a.c.locked(alive, func() error {
		setBack(a.fd)
		if !isAt(a.lock, a.c.fd, a.c.head.Agent+"/"+lockName) {
			return errRemoved
		}
		return do()
	})
}

// put: what is in the way of this file is judged in this order: the agent
// itself, its share, the disk, the cache's limit. Only for the last do others
// go, and only when that makes the room. An index is no new contents: one may
// be written for an agent that gets nothing new for want of room, but nobody
// goes for it.
func (a *agentDir) put(name string, data []byte, alive func()) error {
	alive = paced(alive)
	return a.changing(alive, func() error {
		c, h, size := a.c, a.c.head, onDisk(int64(len(data)))
		why := h.verdict()
		if why == "too-large" || why == "no-room" && name != "index" {
			return errNoRoom
		}
		now, err := c.count(true, alive)
		if err != nil {
			return err
		}
		if now.of(h.Agent)+size > h.share() {
			return errNoRoom
		}
		free, err := c.free()
		if err != nil {
			return err
		}
		if free-size < h.Free || c.budget >= 0 && size > c.budget {
			return errDiskFull
		}
		total, most := now.total, h.allowed()
		if most >= 0 && total+size > most {
			if why != "" {
				return errNoRoom
			}
			missing := total + size - most
			freed := c.evict(now.others(h.Agent), missing, false, alive)
			total -= freed
			c.spend(-freed)
			if freed < missing {
				return errNoRoom
			}
		}
		room := int64(math.MaxInt64)
		if most >= 0 {
			room = most - total
		}
		before, _, err := takenBy(a.fd, name)
		if err != nil {
			return ioFailed("cannot look at a stored file", err)
		}
		took, err := a.write(name, data, room)
		if err == nil {
			c.spend(took - before)
		}
		return err
	})
}

// spend takes from what this session may add to the disk.
func (c *cache) spend(n int64) {
	if c.budget >= 0 {
		c.budget = max(0, c.budget-n)
	}
}

// write writes the file in full, then gives it its name. room is what it may
// take: a file can need more blocks than its bytes.
func (a *agentDir) write(name string, data []byte, room int64) (took int64, err error) {
	fresh := "n-" + random()
	fd, err := unix.Openat(a.fd, fresh, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return 0, refused(err)
	}
	took, err = fillFile(fd, data)
	if e := unix.Close(fd); err == nil && e != unix.EINTR {
		err = e
	}
	switch {
	case err != nil:
		err = refused(err)
	case took > room:
		err = errNoRoom
	default:
		if err = renameAt(a.fd, fresh, a.fd, name); err != nil {
			err = refused(err)
		}
	}
	if err != nil {
		unlinkAt(a.fd, fresh, 0)
	}
	return took, err
}

func fillFile(fd int, data []byte) (took int64, err error) {
	// The blocks are asked for at once: a disk that is full says so now, and a
	// file system that would set aside more for a growing file doesn't. Where
	// that isn't known the writing alone decides.
	if len(data) > 0 {
		for err = unix.EINTR; err == unix.EINTR; {
			err = fallocate(fd, 0, 0, int64(len(data)))
		}
		if isFull(err) {
			return 0, err
		}
	}
	for len(data) > 0 {
		n, err := writeTo(fd, data)
		if err != nil && err != unix.EINTR {
			return 0, err
		}
		data = data[max(n, 0):]
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, err
	}
	return takes(&st), nil
}

func isFull(err error) bool {
	return err == unix.ENOSPC || err == unix.EDQUOT || err == unix.EFBIG
}

// refused is what a failed write is: a full disk, or a failure.
func refused(err error) error {
	if isFull(err) {
		return errDiskFull
	}
	return ioFailed("cannot write into the cache", err)
}

func (a *agentDir) read(name string) ([]byte, error) {
	setBack(a.fd)
	fd, err := openFile(a.fd, name, unix.O_RDONLY|unix.O_NONBLOCK)
	switch err {
	case nil:
	case unix.ENOENT:
		return nil, fs.ErrNotExist
	case unix.ELOOP:
		return nil, errDamaged
	default:
		return nil, ioFailed("cannot open a stored file", err)
	}
	f := os.NewFile(uintptr(fd), "stored")
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, ioFailed("cannot read a stored file", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > int64(maxSealed) {
		return nil, errDamaged
	}
	data := make([]byte, st.Size)
	n, err := f.ReadAt(data, 0)
	if err != nil && err != io.EOF { // shorter by now: its seal will say so
		return nil, ioFailed("cannot read a stored file", err)
	}
	return data[:n], nil
}

func (a *agentDir) names() ([]string, error) {
	setBack(a.fd)
	names, err := namesIn(a.fd)
	if errors.Is(err, unix.ENOENT) {
		return nil, errRemoved
	} else if err != nil {
		return nil, ioFailed("cannot read the agent's folder", err)
	}
	return slices.DeleteFunc(names, func(n string) bool { return n == lockName || n == usedName }), nil
}

func (a *agentDir) remove(name string, alive func()) error {
	return a.changing(alive, func() error { return a.unlink(name, alive) })
}

func (a *agentDir) unlink(name string, alive func()) error {
	took, _, err := takenBy(a.fd, name)
	if err == nil {
		err = removeTree(a.fd, name, alive)
	}
	if err != nil {
		return ioFailed("cannot remove a stored file", err)
	}
	a.c.spend(-took)
	return nil
}

func (a *agentDir) taken() (sum int64, err error) {
	names, err := a.names()
	if err != nil {
		return 0, err
	}
	for _, n := range names {
		took, _, err := takenBy(a.fd, n)
		if err != nil {
			return 0, ioFailed("cannot count what the agent takes", err)
		}
		sum += took
	}
	return sum, nil
}

func (a *agentDir) markUsed(alive func()) error {
	return a.changing(alive, func() error {
		err := makeUsed(a.fd)
		if err == nil {
			now := unix.Timespec{Nsec: unix.UTIME_NOW}
			err = unix.UtimesNanoAt(a.fd, usedName, []unix.Timespec{now, now}, unix.AT_SYMLINK_NOFOLLOW)
		}
		if err != nil {
			return ioFailed("cannot note the use", err)
		}
		return nil
	})
}

// clear: the index first, so that a kill in the middle leaves no index that
// names what is gone.
func (a *agentDir) clear(alive func()) error {
	alive = paced(alive)
	return a.changing(alive, func() error {
		names, err := a.names()
		if err != nil {
			return err
		}
		for _, n := range append([]string{"index"}, names...) {
			if err := a.unlink(n, alive); err != nil {
				return err
			}
		}
		return nil
	})
}

// close lets the lock go.
func (a *agentDir) close() {
	for _, fd := range []*int{&a.lock, &a.fd} {
		if *fd >= 0 {
			unix.Close(*fd)
		}
		*fd = -1
	}
}

var _ agentFiles = (*agentDir)(nil)
