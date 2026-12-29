// ledger.go: who holds how much of the task's budget.

package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// agentMinMB always stays with the agent.
const agentMinMB = 256

// Limiter sets the agent's own limit and says what the agent uses.
type Limiter interface {
	SetAgentMB(mb int) error
	UseMB() (int, error) // memory.current less file cache, rounded up
}

// Held is one container's share. A container holds its share while Docker's
// status is running, restarting or paused.
type Held struct {
	ID, Name string
	MB       int
	Started  time.Time
	State    string
}

// Refusal says why something is not done; its Text is what the user reads.
type Refusal struct{ Code, Text string }

func (r *Refusal) Error() string { return r.Text }

// A share fits when, with A' = budget - held - mb: A' >= 256 and 0.9 * A' >= what
// the agent uses now. Use that can't be told: refused. The same test holds in
// Begin, Seen and Recount, and in a SetBudget that lowers and is to keep the use,
// with A' = the new budget - held.

// Ledger is safe for simultaneous calls.
//
// Held at every moment, also when a command fails halfway: the agent's limit plus
// all shares is at most the budget. One lock is held over every change, the
// limit command and the usage command included, so a slow command lets nobody
// through on old figures (Snapshot waits too, commandLimit per command at most).
// A share is in the books only once the limit was lowered for it, and the limit
// is raised only after a share has left them.
type Ledger struct {
	mu     sync.Mutex
	budget int
	lim    Limiter
	// builder is the name of the task's builder container, if it may have one
	builder string
	shares  map[string]*share
	// dirty: a command failed, so the limit may not be budget - held. It is
	// never above it for long: Retry sets it.
	dirty bool
	// limit is the most the agent's limit can be now: what was last set, or
	// the higher figure of a command that failed since.
	limit int
	// turn counts every claim begun and ended; touched says for each id the
	// turn of its last one. An entry outlives its share: an old answer about
	// the id may still arrive.
	turn    int
	touched map[string]int
}

// share is what one container holds: the larger of what it holds for good and
// what its open claims ask for.
type share struct {
	info      Held // ID, Name, Started, State
	committed int  // 0: nothing but open claims
	claims    map[*Claim]struct{}
	// overlap: two claims have been open at once, and one is open still. Docker
	// may have served them in either order, so no end of them lowers committed.
	overlap bool
}

func (s *share) mb() int {
	mb := s.committed
	for c := range s.claims {
		mb = max(mb, c.mb)
	}
	return mb
}

// Claim is held by a request that starts, restarts, unpauses or resizes, from
// before Docker is asked until it has answered. While a claim is open, no event
// and no recount frees that id's share.
type Claim struct {
	l  *Ledger
	id string
	mb int
}

// Snapshot is the ledger at one moment.
type Snapshot struct {
	BudgetMB, AgentMB int
	Held              []Held
}

// NewLedger does not touch the limit: that is at most the budget already, or
// the first Recount sets it.
func NewLedger(budgetMB int, lim Limiter) *Ledger {
	return &Ledger{budget: budgetMB, lim: lim, limit: budgetMB, shares: map[string]*share{}, touched: map[string]int{}}
}

// DefaultMB is the limit of a container that names none: a quarter of the
// budget, 256 to 2048 MB, and at least its reservation.
func (l *Ledger) DefaultMB(reservationMB int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(min(max(l.budget/4, 256), 2048), reservationMB)
}

// CanEverFit refuses (*Refusal) what would not fit with nothing else held.
func (l *Ledger) CanEverFit(mb int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if mb <= l.budget-agentMinMB {
		return nil
	}
	return &Refusal{Code: "no-room", Text: fmt.Sprintf("optio: this container needs %d MB, but at most %d MB "+
		"of this task's memory budget (%d MB) can go to containers: %d MB always stay with the agent. "+
		"Name a smaller limit with --memory (in compose: mem_limit).",
		mb, max(l.budget-agentMinMB, 0), l.budget, agentMinMB)}
}

// held is the sum of all shares. l.mu is held.
func (l *Ledger) held() int {
	sum := 0
	for _, s := range l.shares {
		sum += s.mb()
	}
	return sum
}

// agentKeeps is the least limit the agent can have with use: A' >= agentMinMB
// with 0.9 * A' >= use.
func agentKeeps(use int) int { return max(agentMinMB, (use*10+8)/9) }

// room is the test of every share: may this container hold mb in all? It does
// not change anything. l.mu is held.
func (l *Ledger) room(id string, mb int) error {
	if mb <= 0 {
		return &Refusal{Code: "no-limit", Text: "optio: this container has no memory limit, so it can't be " +
			"counted in this task's memory budget. Remove it and create it again."}
	}
	has := 0
	if s := l.shares[id]; s != nil {
		has = s.mb()
	}
	if mb <= has {
		return nil
	}
	use, err := l.lim.UseMB()
	if err != nil {
		return &Refusal{Code: "use-unknown", Text: "optio: how much of this task's memory budget the agent " +
			"uses can't be told right now, so no container is started or made larger. Try again."}
	}
	others := l.held() - has
	free := l.budget - others - agentKeeps(use)
	if mb <= free {
		return nil
	}
	builder := ""
	for other, s := range l.shares {
		if other != id && l.builder != "" && s.info.Name == l.builder {
			builder = fmt.Sprintf("The image builder holds %d MB of it; `docker buildx stop` frees them. ", s.mb())
		}
	}
	if has > 0 { // an update of one that runs
		return &Refusal{Code: "no-room", Text: fmt.Sprintf("optio: this change doesn't fit: the container would need "+
			"%d MB, but only %d MB of this task's memory budget (%d MB) are free for it: other containers hold %d MB, "+
			"the agent and its programs use %d MB. %sName a smaller limit with --memory, or stop another container. "+
			"The container keeps the limit it has.", mb, max(free, 0), l.budget, others, use, builder)}
	}
	return &Refusal{Code: "no-room", Text: fmt.Sprintf("optio: this container needs %d MB, but only %d MB of this "+
		"task's memory budget (%d MB) are free: containers hold %d MB, the agent and its programs use %d MB. "+
		"%sName a smaller limit with --memory (in compose: mem_limit), or stop another container. If the "+
		"container was created already, remove it before you use its name again.",
		mb, max(free, 0), l.budget, others, use, builder)}
}

// apply sets the agent's limit to what the books leave it. l.mu is held.
func (l *Ledger) apply() error {
	mb := l.budget - l.held()
	err := l.lim.SetAgentMB(mb)
	l.dirty = err != nil
	if err != nil {
		l.limit = max(l.limit, mb)
	} else {
		l.limit = mb
	}
	return err
}

var errNotLowered = &Refusal{Code: "limit-failed", Text: "optio: the agent's memory limit could not be " +
	"lowered to make room, so this container is not started or made larger."}

// entry finds or makes the share of h.ID and notes what h says about it.
func (l *Ledger) entry(h Held) *share {
	s := l.shares[h.ID]
	if s == nil {
		s = &share{info: Held{ID: h.ID}, claims: map[*Claim]struct{}{}}
		l.shares[h.ID] = s
	}
	if h.Name != "" {
		s.info.Name = h.Name
	}
	if h.State != "" {
		s.info.State = h.State
	}
	if !h.Started.IsZero() {
		s.info.Started = h.Started
	}
	return s
}

// drop forgets a share that holds nothing.
func (l *Ledger) drop(id string) {
	if s := l.shares[id]; s != nil && s.committed == 0 && len(s.claims) == 0 {
		delete(l.shares, id)
	}
}

// Turn is asked before Docker is asked, and handed to Seen or Recount with the
// answer. It guards against claims only: a container that is stopped or removed
// ends no claim, so a "running" answer that is older than such an end, and seen
// after it, takes the share again until the next look. That is within the
// budget; whoever looks can rule it out by asking and telling one at a time.
func (l *Ledger) Turn() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.turn
}

// touch notes that a claim of id began or ended. l.mu is held.
func (l *Ledger) touch(id string) {
	l.turn++
	l.touched[id] = l.turn
}

// passedOver: an answer asked at turn says nothing about id, since a claim of
// it is open, or began or ended afterwards. l.mu is held.
func (l *Ledger) passedOver(turn int, id string) bool {
	s := l.shares[id]
	return l.touched[id] > turn || s != nil && len(s.claims) > 0
}

// Begin claims mb for the container, or refuses (*Refusal). A new share or a
// larger one: the agent's limit goes down first.
func (l *Ledger) Begin(id, name string, mb int) (*Claim, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.room(id, mb); err != nil {
		return nil, err
	}
	before := l.held()
	s := l.entry(Held{ID: id, Name: name})
	c := &Claim{l: l, id: id, mb: mb}
	s.overlap = s.overlap || len(s.claims) > 0
	s.claims[c] = struct{}{}
	if l.held() > before && l.apply() != nil {
		delete(s.claims, c)
		l.drop(id)
		return nil, errNotLowered
	}
	l.touch(id)
	return c, nil
}

// Done ends the claim. Not ok: back to what was before Begin (a share held
// before stays). Ok and smaller than before: only now the agent's limit goes up.
// Claims of one container that overlapped leave it the largest of what it held
// and of those that ended ok; the look that follows brings that down.
func (c *Claim) Done(ok bool) {
	l := c.l
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.shares[c.id]
	if s == nil {
		return
	}
	if _, open := s.claims[c]; !open {
		return
	}
	before := l.held()
	delete(s.claims, c)
	l.touch(c.id)
	if ok {
		if s.overlap {
			s.committed = max(s.committed, c.mb)
		} else {
			s.committed = c.mb
		}
		if s.info.State == "" {
			s.info.State = "running"
		}
		if s.info.Started.IsZero() {
			s.info.Started = time.Now()
		}
	}
	s.overlap = s.overlap && len(s.claims) > 0
	l.drop(c.id)
	if l.held() < before {
		l.apply() // a failure leaves the limit low; Retry raises it
	}
}

// Seen takes what an inspect says: holds and no share yet: taken through the
// same test, *Refusal when it doesn't fit; not holds: freed. A share whose size
// the inspect gives differently follows it, a larger one through the same test.
// An answer that is passedOver changes nothing.
func (l *Ledger) Seen(turn int, h Held, holds bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.passedOver(turn, h.ID) {
		return nil
	}
	before := l.held()
	if !holds {
		delete(l.shares, h.ID)
		if l.held() < before {
			l.apply()
		}
		return nil
	}
	if err := l.room(h.ID, h.MB); err != nil {
		return err
	}
	s := l.entry(h)
	had := s.committed
	s.committed = h.MB
	switch after := l.held(); {
	case after < before:
		l.apply()
	case after > before && l.apply() != nil:
		s.committed = had
		l.drop(h.ID)
		return errNotLowered
	}
	return nil
}

// Recount takes the containers that hold now: held ones stay, gone ones are
// freed, new ones go through the same test, oldest first; what doesn't fit is
// returned, newest first. An id that is passedOver is neither freed nor taken
// nor returned: its share stays as it is. It always sets the agent's limit; when
// that fails and the limit may be above what the books now leave it (a lowering),
// nothing new or larger is taken.
func (l *Ledger) Recount(turn int, now []Held) (excess []Held) {
	l.mu.Lock()
	defer l.mu.Unlock()
	there := map[string]bool{}
	for _, h := range now {
		there[h.ID] = true
	}
	for id := range l.shares {
		if !there[id] && !l.passedOver(turn, id) {
			delete(l.shares, id)
		}
	}
	now = slices.Clone(now)
	slices.SortStableFunc(now, func(a, b Held) int { return a.Started.Compare(b.Started) })
	type taken struct {
		h   Held
		had int
	}
	var grown []taken
	for _, h := range now {
		if l.passedOver(turn, h.ID) {
			continue
		}
		if l.room(h.ID, h.MB) != nil {
			excess = append(excess, h)
			continue
		}
		s := l.entry(h)
		if h.MB > s.committed {
			grown = append(grown, taken{h, s.committed})
		}
		s.committed = h.MB
	}
	if l.apply() != nil && l.limit > l.budget-l.held() {
		for _, t := range grown {
			l.shares[t.h.ID].committed = t.had
			l.drop(t.h.ID)
			excess = append(excess, t.h)
		}
	}
	slices.SortStableFunc(excess, func(a, b Held) int { return b.Started.Compare(a.Started) })
	return excess
}

// The codes of a start that can't take over what runs.
const (
	containersHold = "containers-hold"
	useUnknown     = "use-unknown"
)

// TakeOver counts all of now as it runs and sets the agent's limit, or changes
// nothing: the test and the taking are one act under the lock, with one reading
// of the use. It is for a gate's start, when nothing is held yet. The error is a
// *Failure: "containers-hold" with the names of those in the way, or
// "use-unknown". A limit that can't be set is the limiter's to note.
func (l *Ledger) TakeOver(now []Held) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.fitsAll(now); err != nil {
		return err
	}
	for _, h := range now {
		l.entry(h).committed = h.MB
	}
	l.apply()
	return nil
}

// fitsAll is the test of TakeOver. l.mu is held.
func (l *Ledger) fitsAll(now []Held) error {
	if len(now) == 0 {
		return nil
	}
	sum := 0
	var all, unlimited []string
	for _, h := range now {
		sum += h.MB
		all = append(all, h.Name)
		if h.MB <= 0 {
			unlimited = append(unlimited, h.Name)
		}
	}
	slices.Sort(all)
	slices.Sort(unlimited)
	hold := func(names []string, why string) error {
		return &Failure{Code: containersHold, Text: fmt.Sprintf("optio: %s: %s. Nothing was stopped: stop or remove "+
			"them, or give the task more memory.", why, strings.Join(names, ", ")),
			Extra: map[string]any{"containers": names, "containersMb": sum}}
	}
	tooMuch := fmt.Sprintf("the containers that run already hold %d MB of this task's memory budget (%d MB), "+
		"and %d MB always stay with the agent", sum, l.budget, agentMinMB)
	switch {
	case sum > l.budget-agentMinMB:
		return hold(all, tooMuch)
	case len(unlimited) > 0:
		return hold(unlimited, "these containers run without a memory limit, so they can't be counted in this "+
			"task's memory budget")
	}
	use, err := l.lim.UseMB()
	if err != nil {
		return &Failure{Code: useUnknown, Text: "optio: how much of this task's memory budget the agent's programs " +
			"use can't be told right now, so the containers that run can't be counted. Try again."}
	}
	if l.budget-sum < agentKeeps(use) {
		return hold(all, fmt.Sprintf("the containers that run already hold %d MB of this task's memory budget "+
			"(%d MB), too much beside the %d MB that the agent's programs use", sum, l.budget, use))
	}
	return nil
}

// SetBudget changes the budget, or refuses (*Refusal, code "held"; code
// "limit-failed": the old budget stays). With keepUse a lowering is refused too,
// when the agent would keep less than its use needs (code "no-room"), or the use
// can't be told (code "use-unknown"): nothing changes then. The test and the
// lowering are one act under the lock, so that a claim comes before or after,
// never between.
func (l *Ledger) SetBudget(mb int, keepUse bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	held := l.held()
	if mb-held < agentMinMB {
		return &Refusal{Code: "held", Text: fmt.Sprintf("optio: containers hold %d MB of the budget; with %d MB "+
			"for the agent it can't be below %d MB.", held, agentMinMB, held+agentMinMB)}
	}
	if keepUse && mb < l.budget {
		use, err := l.lim.UseMB()
		if err != nil {
			return &Refusal{Code: "use-unknown", Text: "optio: how much of this task's memory budget the agent " +
				"uses can't be told right now, so the budget is not lowered. Try again."}
		}
		if keep := agentKeeps(use); mb-held < keep {
			return &Refusal{Code: "no-room", Text: fmt.Sprintf("optio: with a budget of %d MB the agent would keep "+
				"%d MB, too little for the %d MB that it and its programs use now: containers hold %d MB, so the "+
				"budget can't be below %d MB at present.", mb, mb-held, use, held, held+keep)}
		}
	}
	old := l.budget
	l.budget = mb
	if l.apply() == nil {
		return nil
	}
	l.budget = old
	l.dirty = true
	if mb > old {
		// Half done, the limit would be above the old budget, which stays the
		// wanted figure: set it now, and if that fails too, Retry does.
		l.apply()
	}
	return &Refusal{Code: "limit-failed", Text: "optio: the agent's memory limit could not be set."}
}

// Snapshot is the books at one moment; Held is in the order of starting.
func (l *Ledger) Snapshot() Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := Snapshot{BudgetMB: l.budget, AgentMB: l.budget - l.held(), Held: []Held{}}
	for _, s := range l.shares {
		h := s.info
		h.MB = s.mb()
		if h.State == "" {
			h.State = "starting"
		}
		out.Held = append(out.Held, h)
	}
	slices.SortFunc(out.Held, func(a, b Held) int {
		return cmp.Or(a.Started.Compare(b.Started), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// Retry repeats a SetAgentMB that failed.
func (l *Ledger) Retry() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dirty {
		l.apply()
	}
}
