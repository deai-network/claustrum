package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

func newTestLedger(budget, use int) (*Ledger, *fakeLimiter) {
	l := &fakeLimiter{use: use, agent: budget}
	return NewLedger(budget, l), l
}

func mustBegin(t *testing.T, l *Ledger, id string, mb int) *Claim {
	t.Helper()
	c, err := l.Begin(id, id, mb)
	if err != nil {
		t.Fatalf("Begin(%s, %d): %v", id, mb, err)
	}
	return c
}

func take(t *testing.T, l *Ledger, id string, mb int) {
	t.Helper()
	mustBegin(t, l, id, mb).Done(true)
}

func refused(t *testing.T, err error, code string) *Refusal {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("want a refusal %q, got %v", code, err)
	}
	if r.Code != code {
		t.Fatalf("code %q, want %q (%s)", r.Code, code, r.Text)
	}
	return r
}

// check looks at what the ledger says and what the limit was set to.
func check(t *testing.T, l *Ledger, lim *fakeLimiter, held, agent int) {
	t.Helper()
	s := l.Snapshot()
	sum := 0
	for _, h := range s.Held {
		sum += h.MB
	}
	if sum != held || s.AgentMB != s.BudgetMB-held || lim.agentMB() != agent {
		t.Fatalf("held %d, agentMB %d, limit %d; want held %d, limit %d (calls %v)",
			sum, s.AgentMB, lim.agentMB(), held, agent, lim.calls())
	}
}

func TestTheAgentsLimitGoesDownBeforeTheContainerIsTaken(t *testing.T) {
	l, lim := newTestLedger(4096, 100)
	entered, release := make(chan int), make(chan struct{})
	lim.onSet = func(mb int) { entered <- mb; <-release }
	got := make(chan error)
	go func() { _, err := l.Begin("a", "db", 1024); got <- err }()
	if mb := <-entered; mb != 3072 {
		t.Fatalf("limit set to %d", mb)
	}
	select {
	case <-got:
		t.Fatal("Begin answered before the limit was set")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 1024, 3072)
}

func TestTwoStartsAtOnceNeverShareAShare(t *testing.T) {
	l, lim := newTestLedger(1024, 0)
	lim.onSet = func(int) { time.Sleep(5 * time.Millisecond) } // a slow command
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := l.Begin(fmt.Sprint(i), "c", 256)
			if err != nil {
				return
			}
			c.Done(true)
			mu.Lock()
			taken++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if taken != 3 {
		t.Fatalf("%d taken", taken)
	}
	check(t, l, lim, 768, 256)
}

func TestAStartIsRefusedWhenTheAgentUsesTheMemory(t *testing.T) {
	l, lim := newTestLedger(2048, 1500)
	_, err := l.Begin("a", "db", 512)
	refused(t, err, "no-room")
	if len(lim.calls()) != 0 {
		t.Fatalf("limit touched: %v", lim.calls())
	}
	check(t, l, lim, 0, 2048)
}

func TestTheRefusalSaysWhatIsFree(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 2048)
	lim.change(func(f *fakeLimiter) { f.use = 1536 })
	_, err := l.Begin("b", "web", 1024)
	want := "optio: this container needs 1024 MB, but only 341 MB of this task's memory budget (4096 MB) are free: " +
		"containers hold 2048 MB, the agent and its programs use 1536 MB. Name a smaller limit with --memory " +
		"(in compose: mem_limit), or stop another container. If the container was created already, remove it " +
		"before you use its name again."
	if got := refused(t, err, "no-room").Text; got != want {
		t.Fatalf("text:\n%s", got)
	}
	_, err = l.Begin("b", "web", 342)
	refused(t, err, "no-room")
	take(t, l, "b", 341)
}

func TestUseThatCannotBeToldIsRefused(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	lim.useErr = errors.New("gone")
	_, err := l.Begin("a", "db", 512)
	refused(t, err, "use-unknown")
	refused(t, l.Seen(l.Turn(), Held{ID: "b", MB: 512}, true), "use-unknown")
	if ex := l.Recount(l.Turn(), []Held{{ID: "c", MB: 512}}); len(ex) != 1 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 0, 4096)
}

func TestAFailedLoweringTakesNothing(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	lim.setErr = errors.New("no")
	_, err := l.Begin("a", "db", 1024)
	refused(t, err, "limit-failed")
	check(t, l, lim, 0, 4096)
	// The command may have got half way: Retry sets what holds.
	lim.change(func(f *fakeLimiter) { f.setErr = nil })
	l.Retry()
	if got := lim.calls(); !slices.Equal(got, []int{3072, 4096}) {
		t.Fatalf("calls %v", got)
	}
}

func TestAFailedRaisingIsRepeatedByRetry(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	l.Retry()
	lim.change(func(f *fakeLimiter) { f.setErr = errors.New("no") })
	if err := l.Seen(l.Turn(), Held{ID: "a"}, false); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 0, 3072)
	l.Retry() // fails again, stays to be done
	lim.change(func(f *fakeLimiter) { f.setErr = nil })
	l.Retry()
	l.Retry()
	check(t, l, lim, 0, 4096)
	if got := lim.calls(); !slices.Equal(got, []int{3072, 4096, 4096, 4096}) {
		t.Fatalf("calls %v", got)
	}
}

func TestDefault(t *testing.T) {
	for _, c := range []struct{ budget, reservation, want int }{
		{512, 0, 256}, {4096, 0, 1024}, {16384, 0, 2048}, {4096, 1500, 1500}, {16384, 3000, 3000},
	} {
		l, _ := newTestLedger(c.budget, 0)
		if got := l.DefaultMB(c.reservation); got != c.want {
			t.Errorf("budget %d, reservation %d: %d, want %d", c.budget, c.reservation, got, c.want)
		}
	}
}

func TestABudgetOf511NeverFitsAContainer(t *testing.T) {
	l, lim := newTestLedger(511, 0)
	refused(t, l.CanEverFit(l.DefaultMB(0)), "no-room")
	_, err := l.Begin("a", "db", l.DefaultMB(0))
	refused(t, err, "no-room")
	check(t, l, lim, 0, 511)
	l, _ = newTestLedger(512, 1000)
	if err := l.CanEverFit(256); err != nil { // use and what is held don't matter
		t.Fatal(err)
	}
}

func TestALateEndDoesNotFreeAnOpenClaim(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	c := mustBegin(t, l, "a", 1024)
	l.Seen(l.Turn(), Held{ID: "a"}, false)
	if ex := l.Recount(l.Turn(), nil); len(ex) != 0 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 1024, 3072)
	c.Done(true)
	c.Done(false) // a second end says nothing
	check(t, l, lim, 1024, 3072)
}

func TestAFailedStartTakesNothing(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	mustBegin(t, l, "a", 1024).Done(false)
	check(t, l, lim, 0, 4096)
}

func TestAFailedUnpauseKeepsTheShareItHeld(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	mustBegin(t, l, "a", 1024).Done(false)
	check(t, l, lim, 1024, 3072)
}

func TestTwoClaimsOfOneContainer(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	a := mustBegin(t, l, "a", 1024)
	b := mustBegin(t, l, "a", 2048)
	check(t, l, lim, 2048, 2048)
	a.Done(true)
	check(t, l, lim, 2048, 2048)
	b.Done(false)
	check(t, l, lim, 1024, 3072)
}

func TestARunningContainerWithoutAShareIsTakenOrRefused(t *testing.T) {
	l, lim := newTestLedger(2048, 0)
	if err := l.Seen(l.Turn(), Held{ID: "a", Name: "db", MB: 1024, State: "running"}, true); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 1024, 1024)
	refused(t, l.Seen(l.Turn(), Held{ID: "b", MB: 1024, State: "running"}, true), "no-room")
	refused(t, l.Seen(l.Turn(), Held{ID: "c", MB: 0, State: "running"}, true), "no-limit")
	check(t, l, lim, 1024, 1024)
	lim.change(func(f *fakeLimiter) { f.setErr = errors.New("no") })
	refused(t, l.Seen(l.Turn(), Held{ID: "d", MB: 256, State: "running"}, true), "limit-failed")
	if s := l.Snapshot(); len(s.Held) != 1 || s.Held[0].Name != "db" || s.Held[0].State != "running" {
		t.Fatalf("held %+v", s.Held)
	}
}

func TestSeenFollowsTheSizeAnInspectSays(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	if err := l.Seen(l.Turn(), Held{ID: "a", MB: 512, State: "paused"}, true); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 512, 3584)
	if err := l.Seen(l.Turn(), Held{ID: "a", MB: 2048}, true); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 2048, 2048)
	refused(t, l.Seen(l.Turn(), Held{ID: "a", MB: 4000}, true), "no-room")
	check(t, l, lim, 2048, 2048)
}

func TestRecountNeverSqueezesBelowUse(t *testing.T) {
	l, lim := newTestLedger(4096, 2000) // the agent's limit must stay >= 2223
	ex := l.Recount(l.Turn(), []Held{{ID: "a", MB: 1024}, {ID: "b", MB: 1024}})
	if len(ex) != 1 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 1024, 3072)
}

func TestRecountNamesTheNewestAsExcess(t *testing.T) {
	l, lim := newTestLedger(2048, 0)
	take(t, l, "gone", 512)
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	ex := l.Recount(l.Turn(), []Held{
		{ID: "new", MB: 768, Started: at(30)},
		{ID: "old", MB: 1024, Started: at(10)},
		{ID: "newest", MB: 512, Started: at(40)},
		{ID: "mid", MB: 768, Started: at(20)},
	})
	var names []string
	for _, h := range ex {
		names = append(names, h.ID)
	}
	if !slices.Equal(names, []string{"newest", "new"}) {
		t.Fatalf("excess %v", names)
	}
	check(t, l, lim, 1792, 256)
	// Held ones stay, whatever their age.
	if ex := l.Recount(l.Turn(), []Held{{ID: "old", MB: 1024}, {ID: "mid", MB: 768}}); len(ex) != 0 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 1792, 256)
}

func TestRecountSetsTheLimitAlsoWhenNothingChanged(t *testing.T) {
	l, lim := newTestLedger(2048, 0)
	l.Recount(l.Turn(), nil)
	if got := lim.calls(); !slices.Equal(got, []int{2048}) {
		t.Fatalf("calls %v", got)
	}
}

func TestRecountWithAFailedCommandTakesNothingNew(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	lim.change(func(f *fakeLimiter) { f.setErr = errors.New("no") })
	ex := l.Recount(l.Turn(), []Held{{ID: "a", MB: 2048}, {ID: "b", MB: 512}})
	if len(ex) != 2 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 1024, 3072)
}

func TestSetBudgetBelowWhatIsHeldIsRefused(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	refused(t, l.SetBudget(1279, false), "held")
	check(t, l, lim, 1024, 3072)
	if err := l.SetBudget(1280, false); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 1024, 256)
}

func TestAFailedSetBudgetKeepsTheOldOne(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	lim.setErr = errors.New("no")
	refused(t, l.SetBudget(8192, false), "limit-failed")
	if l.Snapshot().BudgetMB != 4096 {
		t.Fatal("budget changed")
	}
	// Half way up would be above the old budget: set back at once, and again later.
	lim.change(func(f *fakeLimiter) { f.setErr = nil })
	l.Retry()
	if got := lim.calls(); !slices.Equal(got, []int{8192, 4096, 4096}) {
		t.Fatalf("calls %v", got)
	}
}

func TestGrowingLowersTheAgentFirstShrinkingRaisesItLast(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	c := mustBegin(t, l, "a", 2048)
	check(t, l, lim, 2048, 2048)
	c.Done(true)
	c = mustBegin(t, l, "a", 512)
	check(t, l, lim, 2048, 2048)
	c.Done(true)
	check(t, l, lim, 512, 3584)
}

func TestAnOldCreatedAnswerAfterAFinishedStartFreesNothing(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	turn := l.Turn() // Docker is asked here and says "created"
	take(t, l, "a", 1024)
	if err := l.Seen(turn, Held{ID: "a", State: "created"}, false); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 1024, 3072)
	// An answer asked for after the start counts.
	l.Seen(l.Turn(), Held{ID: "a"}, false)
	check(t, l, lim, 0, 4096)
}

func TestAnAnswerAskedWhileAClaimWasOpenIsPassedOverAfterItsEnd(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	c := mustBegin(t, l, "a", 1024)
	turn := l.Turn()
	c.Done(true)
	l.Seen(turn, Held{ID: "a"}, false)
	if ex := l.Recount(turn, nil); len(ex) != 0 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 1024, 3072)
}

func TestAnOldListDoesNotTouchWhatStartedOrEndedMeanwhile(t *testing.T) {
	l, lim := newTestLedger(2048, 0)
	take(t, l, "steady", 256)
	take(t, l, "shrunk", 512)
	turn := l.Turn()                           // the list is asked for here
	take(t, l, "new", 512)                     // started meanwhile: not in the list
	take(t, l, "shrunk", 256)                  // resized: the list has the old size
	mustBegin(t, l, "failed", 256).Done(false) // and one start that failed
	ex := l.Recount(turn, []Held{
		{ID: "shrunk", MB: 1500}, // would not fit: neither taken nor excess
		{ID: "failed", MB: 256},  // neither taken
	})
	if len(ex) != 0 {
		t.Fatalf("excess %v", ex)
	}
	// "steady" is gone and freed; the others keep what they have.
	check(t, l, lim, 768, 1280)
}

// A stop is no claim, so the turn does not guard against it: an answer older
// than the stop takes the share again. The sum stays within the budget (the
// agent's limit goes down for it), and the next look frees it.
func TestAnOldRunningAnswerAfterAFinishedStopIsHarmless(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "a", 1024)
	turn := l.Turn()                       // says "running"
	l.Seen(l.Turn(), Held{ID: "a"}, false) // the stop is seen first
	check(t, l, lim, 0, 4096)
	if err := l.Seen(turn, Held{ID: "a", MB: 1024, State: "running"}, true); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 1024, 3072)
	l.Seen(l.Turn(), Held{ID: "a"}, false)
	check(t, l, lim, 0, 4096)
}

// Claims of one container that overlap: Docker may have served them in either
// order, so the share is the largest any of them may have left, until a look.
func TestOverlappingClaimsKeepTheLargest(t *testing.T) {
	for name, c := range map[string]struct {
		held, first, second int
		secondEndsFirst     bool
		firstOK, secondOK   bool
		want                int
	}{
		"restart, update":           {512, 512, 2048, false, true, true, 2048},
		"update ends, then restart": {512, 512, 2048, true, true, true, 2048},
		"restart fails":             {512, 512, 2048, true, false, true, 2048},
		"update fails":              {512, 512, 2048, false, true, false, 512},
		"up, then down":             {1024, 2048, 512, false, true, true, 2048},
		"down ends first":           {1024, 2048, 512, true, true, true, 2048},
		"both down":                 {1024, 512, 256, false, true, true, 1024},
		"both fail":                 {1024, 2048, 512, true, false, false, 1024},
		"a new one, started twice":  {0, 512, 512, false, true, false, 512},
	} {
		t.Run(name, func(t *testing.T) {
			l, lim := newTestLedger(4096, 0)
			if c.held > 0 {
				take(t, l, "a", c.held)
			}
			a := mustBegin(t, l, "a", c.first)
			b := mustBegin(t, l, "a", c.second)
			if c.secondEndsFirst {
				b.Done(c.secondOK)
				a.Done(c.firstOK)
			} else {
				a.Done(c.firstOK)
				b.Done(c.secondOK)
			}
			check(t, l, lim, c.want, 4096-c.want)
			// The look after the last Done brings it to what Docker has.
			if err := l.Seen(l.Turn(), Held{ID: "a", MB: 256}, true); err != nil {
				t.Fatal(err)
			}
			check(t, l, lim, 256, 3840)
			// The overlap is over: a smaller claim counts again.
			take(t, l, "a", 128)
			check(t, l, lim, 128, 3968)
		})
	}
}

func TestRecountWithAFailedRaiseKeepsWhatFits(t *testing.T) {
	l, lim := newTestLedger(4096, 0)
	take(t, l, "gone", 1000)
	lim.change(func(f *fakeLimiter) { f.setErr = errors.New("no") })
	if ex := l.Recount(l.Turn(), []Held{{ID: "b", MB: 500}}); len(ex) != 0 {
		t.Fatalf("excess %v", ex)
	}
	check(t, l, lim, 500, 3096)
	lim.change(func(f *fakeLimiter) { f.setErr = nil })
	l.Retry()
	check(t, l, lim, 500, 3596)
}

// Many callers at once, commands that fail halfway or all the way: the limit that
// may be in force plus what Docker may have been allowed never passes the budget.
func TestTheSumNeverPassesTheBudget(t *testing.T) {
	const budget = 2048
	lim := &flakyLimiter{limit: budget}
	l := NewLedger(budget, lim)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprint(w)
			for range 100 {
				mb := 64 + rand.IntN(512)
				c, err := l.Begin(id, id, mb)
				if err != nil {
					continue
				}
				lim.running(id, mb) // Docker has it now
				c.Done(true)
				lim.running(id, 0)
				l.Seen(l.Turn(), Held{ID: id}, false)
				l.Retry()
			}
		}()
	}
	wg.Wait()
	if lim.worst > budget {
		t.Fatalf("limit + containers reached %d of %d", lim.worst, budget)
	}
}

// flakyLimiter fails every third call, after having applied every other of those.
type flakyLimiter struct {
	mu                   sync.Mutex
	n, limit, sum, worst int
	conts                map[string]int
}

func (f *flakyLimiter) SetAgentMB(mb int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	if f.n%3 == 0 {
		if f.n%2 == 0 {
			f.limit = mb
			f.worst = max(f.worst, f.limit+f.sum)
		}
		return errors.New("flaky")
	}
	f.limit = mb
	f.worst = max(f.worst, f.limit+f.sum)
	return nil
}

func (f *flakyLimiter) UseMB() (int, error) { return 0, nil }

func (f *flakyLimiter) running(id string, mb int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conts == nil {
		f.conts = map[string]int{}
	}
	f.sum += mb - f.conts[id]
	f.conts[id] = mb
	f.worst = max(f.worst, f.limit+f.sum)
}

// keptUse is a budget of 8192 with 2048 held, so 6144 are the agent's.
func keptUse(t *testing.T, use int) (*Ledger, *fakeLimiter) {
	t.Helper()
	l, lim := newTestLedger(8192, 0)
	take(t, l, "a", 2048)
	lim.change(func(f *fakeLimiter) { f.use = use })
	return l, lim
}

// unchanged: the budget, the limit and the calls of the limit command are those
// of keptUse.
func unchanged(t *testing.T, l *Ledger, lim *fakeLimiter) {
	t.Helper()
	check(t, l, lim, 2048, 6144)
	if b := l.Snapshot().BudgetMB; b != 8192 || !slices.Equal(lim.calls(), []int{6144}) {
		t.Fatalf("budget %d, calls %v", b, lim.calls())
	}
}

func TestALoweringThatKeepsTheUse(t *testing.T) {
	l, lim := keptUse(t, 3000)
	if err := l.SetBudget(7680, true); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 2048, 5632)
}

func TestALoweringBelowTheUseIsRefused(t *testing.T) {
	l, lim := keptUse(t, 5500)
	want := "optio: with a budget of 7680 MB the agent would keep 5632 MB, too little for the 5500 MB that it " +
		"and its programs use now: containers hold 2048 MB, so the budget can't be below 8160 MB at present."
	if got := refused(t, l.SetBudget(7680, true), "no-room").Text; got != want {
		t.Fatalf("text:\n%s", got)
	}
	unchanged(t, l, lim)
	refused(t, l.SetBudget(8159, true), "no-room")
	if err := l.SetBudget(8160, true); err != nil { // 6112 * 0.9 = 5500.8
		t.Fatal(err)
	}
}

func TestALoweringWithAnUnknownUseIsRefused(t *testing.T) {
	l, lim := keptUse(t, 0)
	lim.change(func(f *fakeLimiter) { f.useErr = errors.New("gone") })
	refused(t, l.SetBudget(7680, true), "use-unknown")
	unchanged(t, l, lim)
}

func TestKeptUseStillRefusesWhatContainersHold(t *testing.T) {
	l, lim := keptUse(t, 0)
	refused(t, l.SetBudget(2303, true), "held")
	unchanged(t, l, lim)
}

func TestALoweringWithoutTheFlagAsksNoUse(t *testing.T) {
	l, lim := keptUse(t, 5500)
	lim.change(func(f *fakeLimiter) { f.useErr = errors.New("gone") })
	if err := l.SetBudget(7680, false); err != nil {
		t.Fatal(err)
	}
	check(t, l, lim, 2048, 5632)
}

func TestARaisingThatKeepsTheUseAsksNone(t *testing.T) {
	l, lim := keptUse(t, 9000)
	lim.change(func(f *fakeLimiter) { f.useErr = errors.New("gone") })
	for _, mb := range []int{8192, 9216} {
		if err := l.SetBudget(mb, true); err != nil {
			t.Fatal(err)
		}
		check(t, l, lim, 2048, mb-2048)
	}
}

func TestAFailedLoweringThatKeepsTheUseKeepsTheOldBudget(t *testing.T) {
	l, lim := keptUse(t, 3000)
	lim.change(func(f *fakeLimiter) { f.setErr = errors.New("no") })
	refused(t, l.SetBudget(7680, true), "limit-failed")
	if b := l.Snapshot().BudgetMB; b != 8192 {
		t.Fatalf("budget %d", b)
	}
	lim.change(func(f *fakeLimiter) { f.setErr = nil })
	l.Retry()
	check(t, l, lim, 2048, 6144)
}

// A container that starts in the same moment comes before the lowering or after
// it: one of the two is refused, and no limit ever set is below what the use
// needs.
func TestAClaimAndALoweringThatKeepsTheUseAtOnce(t *testing.T) {
	const use = 3000
	first := map[bool]int{} // by whether the claim won
	for round := range 200 {
		l, lim := newTestLedger(8192, use)
		lim.onSet = func(mb int) {
			if 9*mb < 10*use {
				t.Errorf("limit set to %d with %d in use", mb, use)
			}
			runtime.Gosched()
		}
		var claimErr, setErr error
		var wg sync.WaitGroup
		wg.Add(2)
		claim := func() {
			defer wg.Done()
			var c *Claim
			if c, claimErr = l.Begin("a", "db", 2048); claimErr == nil {
				c.Done(true)
			}
		}
		lower := func() { defer wg.Done(); setErr = l.SetBudget(4608, true) }
		if round%2 == 0 { // either may be served first
			go claim()
			go lower()
		} else {
			go lower()
			go claim()
		}
		wg.Wait()
		if (claimErr == nil) == (setErr == nil) {
			t.Fatalf("claim %v, set-budget %v", claimErr, setErr)
		}
		s := l.Snapshot()
		held := 0
		for _, h := range s.Held {
			held += h.MB
		}
		if held+lim.agentMB() != s.BudgetMB || 9*lim.agentMB() < 10*use {
			t.Fatalf("budget %d, held %d, limit %d", s.BudgetMB, held, lim.agentMB())
		}
		if t.Failed() {
			return
		}
		first[claimErr == nil]++
	}
	if first[true] == 0 || first[false] == 0 {
		t.Fatalf("one order only: %v", first)
	}
}
