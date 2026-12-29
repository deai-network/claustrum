// watch.go: the gate follows what Docker does with the task's containers.
//
// Events by label, each one a Look; at every (re)connection first Of + Recount,
// Stop of the excess with a notice, then the stream; reconnects after 1 s; every
// 5 s Ledger.Retry. An "oom" event gives one notice per container and 10 s.
//
// Only one look at a time (g.looking: Turn, the inspect or the list, and Seen or
// Recount), so that an older "running" can't follow a newer "exited". What
// doesn't fit is stopped after the lock is released.
//
// connect asks for the stream before it counts, so that nothing that happens
// between the two is lost; the events are read after the count.
//
// The first count, at the gate's start, takes over what runs or fails; later
// ones stop what doesn't fit. A gate that only counts keeps no books: of the
// events it tells the "oom" ones.

package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

var (
	reconnectAfter = time.Second
	retryEvery     = 5 * time.Second
	oomEvery       = 10 * time.Second
)

// dockerWait is how long one question to Docker, or one stop, may take.
var dockerWait = 10 * time.Second

// stopWait is how long connect waits for the stops of what does not fit.
var stopWait = 3 * time.Second

// Both by *Gate and id. unstopped are the containers that did not fit and could
// not be stopped; they are looked at again with every retry. beingStopped keeps
// a second stop of one, and a second notice, away while the first is under way.
var unstopped, beingStopped sync.Map

type containerKey struct {
	g  *Gate
	id string
}

func heldOf(c Container) Held {
	return Held{ID: c.ID, Name: c.Name, MB: c.MemoryMB, Started: c.StartedAt, State: c.Status}
}

// Look inspects the container, tells the ledger (Seen) and stops what doesn't
// fit. It goes by the status, never by an event's name. The proxy calls it once
// more after a claim is done, since events were passed over meanwhile.
func (g *Gate) Look(ctx context.Context, id string) {
	// the caller's request may be over before the look is
	ctx = context.WithoutCancel(ctx)
	h, err := g.see(ctx, id)
	var refused *Refusal
	switch {
	case errors.As(err, &refused):
		g.stopExcess(ctx, h)
	case err != nil:
		// what is held stays held
		log.Printf("looking at a container: %v", err)
	default:
		unstopped.Delete(containerKey{g, id})
	}
}

func (g *Gate) see(ctx context.Context, id string) (Held, error) {
	g.looking.Lock()
	defer g.looking.Unlock()
	// a Docker that hangs must not hold the lock for ever
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	turn := g.Ledger.Turn()
	c, err := g.Docker.Inspect(ctx, id)
	if err != nil {
		return Held{}, err
	}
	if c == nil {
		return Held{}, g.Ledger.Seen(turn, Held{ID: id}, false)
	}
	h := heldOf(*c)
	return h, g.Ledger.Seen(turn, h, holdsShare(c.Status))
}

// stopExcess stops a container that has no share, at once: as long as it runs,
// the budget is not kept.
func (g *Gate) stopExcess(ctx context.Context, h Held) {
	if _, busy := beingStopped.LoadOrStore(containerKey{g, h.ID}, true); busy {
		return
	}
	if g.stop(ctx, h) {
		g.Notes.Add("container-stopped", h.Name, h.MB)
	}
}

// stop is for whoever has put h into beingStopped; it takes it out again.
func (g *Gate) stop(ctx context.Context, h Held) bool {
	key := containerKey{g, h.ID}
	defer beingStopped.Delete(key)
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	if err := g.Docker.Stop(ctx, h.ID, 0); err != nil {
		log.Printf("stopping %s, which does not fit: %v", h.Name, err)
		unstopped.Store(key, true)
		return false
	}
	unstopped.Delete(key)
	return true
}

// stopAll stops them side by side and waits stopWait at most; what takes longer
// goes on in the background, until ctx ends. The notices keep the order given.
func (g *Gate) stopAll(ctx context.Context, excess []Held) {
	before := make(chan struct{})
	close(before)
	for _, h := range excess {
		if _, busy := beingStopped.LoadOrStore(containerKey{g, h.ID}, true); busy {
			continue
		}
		told := make(chan struct{})
		go func(h Held, before <-chan struct{}) {
			defer close(told)
			stopped := g.stop(ctx, h)
			<-before
			if stopped {
				g.Notes.Add("container-stopped", h.Name, h.MB)
			}
		}(h, before)
		before = told
	}
	select {
	case <-before:
	case <-time.After(stopWait):
	}
}

// connect opens the event stream and counts what runs. ready, if given, says
// that this is the gate's start: what runs has to be taken over whole, and ready
// is asked after the count; an error of either ends here, with nothing stopped.
func (g *Gate) connect(ctx context.Context, ready func() error) (<-chan Event, error) {
	stream, cancel := context.WithCancel(ctx)
	// a limit for the opening only, not for the stream
	opening := time.AfterFunc(dockerWait, cancel)
	events, err := g.Docker.Events(stream, g.Label)
	if !opening.Stop() && err == nil {
		err = context.DeadlineExceeded
	}
	var excess []Held
	if err == nil && g.Ledger != nil {
		excess, err = g.count(ctx, ready != nil)
	}
	if err == nil && ready != nil {
		err = ready()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	context.AfterFunc(ctx, cancel)
	g.stopAll(ctx, excess) // newest first
	return events, nil
}

// count tells the ledger what runs now; it answers what doesn't fit. With
// takeOver nothing may be left out: see Ledger.TakeOver.
func (g *Gate) count(ctx context.Context, takeOver bool) ([]Held, error) {
	g.looking.Lock()
	defer g.looking.Unlock()
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	turn := g.Ledger.Turn()
	all, err := g.Docker.Of(ctx, g.Label)
	if err != nil {
		return nil, err
	}
	var now []Held
	for _, c := range all {
		if holdsShare(c.Status) {
			now = append(now, heldOf(c))
		}
	}
	if takeOver {
		if err := g.Ledger.TakeOver(now); err != nil {
			return nil, err
		}
	}
	return g.Ledger.Recount(turn, now), nil
}

// watch follows the stream that connect opened, and connects anew whenever it
// ends, until ctx does.
func (g *Gate) watch(ctx context.Context, events <-chan Event) {
	retry := time.NewTicker(retryEvery)
	defer retry.Stop()
	told := map[string]time.Time{} // the last oom notice, by container id
	for {
		var again <-chan time.Time
		if events == nil {
			again = time.After(reconnectAfter)
		}
		select {
		case <-ctx.Done():
			return
		case <-again:
			var err error
			if events, err = g.connect(ctx, nil); err != nil {
				events = nil
			}
		case <-retry.C:
			if g.Ledger != nil {
				g.Ledger.Retry()
			}
			unstopped.Range(func(k, _ any) bool {
				if key := k.(containerKey); key.g == g {
					g.Look(ctx, key.id)
				}
				return true
			})
		case e, open := <-events:
			if !open {
				events = nil
				continue
			}
			switch e.Action {
			case "oom":
				if last, ok := told[e.ID]; !ok || time.Since(last) >= oomEvery {
					told[e.ID] = time.Now()
					g.noteOOM(ctx, e)
				}
			case "start", "die", "stop", "kill", "update", "pause", "unpause", "destroy":
				if g.Ledger != nil {
					g.Look(ctx, e.ID)
				}
			}
		}
	}
}

func (g *Gate) noteOOM(ctx context.Context, e Event) {
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	name, mb := e.Name, 0
	if c, err := g.Docker.Inspect(ctx, e.ID); err == nil && c != nil {
		name, mb = c.Name, c.MemoryMB
	}
	g.Notes.Add("container-oom", name, mb)
}
