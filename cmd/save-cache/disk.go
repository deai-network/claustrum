package main

import (
	"fmt"
	"path/filepath"
	"time"
)

// errBusy: another session holds the agent's lock.
var errBusy = noCache("busy", "another session is using this agent's cache")

// The two kinds of ErrFull, so that Use.Why can tell them apart.
var (
	errNoRoom   = fmt.Errorf("%w: the limit is reached", ErrFull) // "no-room"
	errDiskFull = fmt.Errorf("%w: the disk is too full", ErrFull) // "disk-full"
)

// cache is one environment's folder, …/optio-save-cache/<32 hex>.
type cache struct {
	dir  string
	head Head
}

// name is the cache's 32 hex digits, as they are sealed into every file.
func (c *cache) name() string { return filepath.Base(c.dir) }

// openCache opens the cache's folder, and makes it when it isn't there.
func openCache(dir string, h Head) (*cache, error) { return nil, errNotBuilt }

// lockAgent makes the folder of the head's agent and takes its lock, waiting
// no longer than wait: errBusy.
func (c *cache) lockAgent(wait time.Duration) (*agentDir, error) { return nil, errNotBuilt }

// makeRoom does what the head asks for before anything is written; "trim" is
// this alone. The answer's Kept and Why say whether the head's agent is to be
// kept. alive as in Store. It is only for making room: use counts.
func (c *cache) makeRoom(alive func()) (Use, error) { return Use{}, errNotBuilt }

// use counts what the cache takes and how many agents are in it, and removes
// nothing. Kept and Why are the caller's to fill in.
func (c *cache) use() (Use, error) { return Use{}, errNotBuilt }

// deleteCache removes the cache's folder with all that is in it.
func deleteCache(dir string) error { return errNotBuilt }

// agentFiles is what the store does with the folder of the agent whose lock it
// holds. A name is that of a file in that folder: "index" or "p-<32 hex>".
type agentFiles interface {
	// put writes a file in full under another name and renames it, within the
	// limit: errNoRoom, errDiskFull. alive as in Store.
	put(name string, data []byte, alive func()) error
	// read gives a file's bytes: fs.ErrNotExist.
	read(name string) ([]byte, error)
	// names lists the files, what a killed writer left too, but not "lock" and
	// "used".
	names() ([]string, error)
	remove(name string) error
	// taken is what this agent's files take on the disk: for each the larger of
	// its blocks and its size rounded up to 4 KiB.
	taken() (int64, error)
	// markUsed sets the time of the last use.
	markUsed() error
	// clear removes all the agent's contents; the lock stays held.
	clear() error
}

// agentDir is the folder of one agent, locked.
type agentDir struct{ c *cache }

func (a *agentDir) put(name string, data []byte, alive func()) error {
	return errNotBuilt
}
func (a *agentDir) read(name string) ([]byte, error) { return nil, errNotBuilt }
func (a *agentDir) names() ([]string, error)         { return nil, errNotBuilt }
func (a *agentDir) remove(name string) error         { return errNotBuilt }
func (a *agentDir) taken() (int64, error)            { return 0, errNotBuilt }
func (a *agentDir) markUsed() error                  { return errNotBuilt }
func (a *agentDir) clear() error                     { return errNotBuilt }

// close lets the lock go.
func (a *agentDir) close() {}

var _ agentFiles = (*agentDir)(nil)
