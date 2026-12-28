package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
)

// A random walk against a model of Docker: requests that overlap, on one
// container too, looks that are told late, recounts, stops, and a limit command
// that fails with or without having set the limit. At every step the agent's
// limit plus the limits of the running containers stays within the budget, and
// once all is answered and looked at, the books are what Docker has.

const modelBudget = 4096

type modelLimiter struct {
	r     *rand.Rand
	flaky bool
	limit int
	// use is above 0, or unknown, during a set-budget only
	use     int
	unknown bool
}

func (m *modelLimiter) SetAgentMB(mb int) error {
	if m.flaky && m.r.IntN(5) == 0 {
		if m.r.IntN(2) == 0 {
			m.limit = mb
		}
		return errors.New("flaky")
	}
	m.limit = mb
	return nil
}

func (m *modelLimiter) UseMB() (int, error) {
	if m.unknown {
		return 0, errors.New("unknown")
	}
	return m.use, nil
}

type modelContainer struct {
	running bool
	mb      int
}

// request is one claim on its way: Docker serves it at some moment before Done.
type request struct {
	id           string
	claim        *Claim
	update       bool
	mb           int
	served, fine bool
}

// look is Turn, later the inspect, and later still the telling.
type look struct {
	turn  int
	all   bool // a Recount
	id    string
	asked bool
	seen  map[string]modelContainer
}

func TestAgainstAModelOfDocker(t *testing.T) {
	ids := []string{"a", "b", "c"}
	sizes := []int{256, 512, 1024, 2048}
	for seed := range uint64(1500) {
		r := rand.New(rand.NewPCG(seed, 1))
		lim := &modelLimiter{r: r, flaky: true, limit: modelBudget}
		l := NewLedger(modelBudget, lim)
		docker := map[string]*modelContainer{}
		for _, id := range ids {
			docker[id] = &modelContainer{mb: sizes[r.IntN(len(sizes))]}
		}
		var requests []*request
		var looks []*look
		var trace []string
		say := func(f string, a ...any) { trace = append(trace, fmt.Sprintf(f, a...)) }
		running := func() (sum int) {
			for _, c := range docker {
				if c.running {
					sum += c.mb
				}
			}
			return sum
		}
		within := func() {
			t.Helper()
			sum := running()
			if lim.limit+sum > modelBudget {
				t.Fatalf("seed %d: limit %d + containers %d: %q", seed, lim.limit, sum, trace)
			}
		}
		serve := func(q *request) {
			c := docker[q.id]
			q.served, q.fine = true, r.IntN(5) != 0 && (!q.update || c.running)
			if q.fine {
				if q.update {
					c.mb = q.mb
				} else {
					c.running = true
				}
			}
			say("serve %s %v %d %v", q.id, q.update, q.mb, q.fine)
		}
		done := func(i int) {
			q := requests[i]
			if !q.served {
				serve(q)
				within()
			}
			say("done %s %v %d %v", q.id, q.update, q.mb, q.fine)
			q.claim.Done(q.fine)
			requests = append(requests[:i], requests[i+1:]...)
		}
		inspect := func(k *look) {
			k.asked, k.seen = true, map[string]modelContainer{}
			for id, c := range docker {
				k.seen[id] = *c
			}
		}
		tell := func(i int) {
			k := looks[i]
			if !k.asked {
				inspect(k)
			}
			looks = append(looks[:i], looks[i+1:]...)
			say("tell %d %v %s %v", k.turn, k.all, k.id, k.seen)
			if k.all {
				var now []Held
				for _, id := range ids {
					if c := k.seen[id]; c.running {
						now = append(now, Held{ID: id, MB: c.mb})
					}
				}
				for _, h := range l.Recount(k.turn, now) {
					docker[h.ID].running = false // the gate stops it
				}
				return
			}
			c := k.seen[k.id]
			if l.Seen(k.turn, Held{ID: k.id, MB: c.mb}, c.running) != nil {
				docker[k.id].running = false
			}
		}
		for range 60 {
			id := ids[r.IntN(len(ids))]
			switch r.IntN(10) {
			case 0, 1:
				q := &request{id: id, update: r.IntN(2) == 0, mb: docker[id].mb}
				if q.update {
					if !docker[id].running {
						break
					}
					q.mb = sizes[r.IntN(len(sizes))]
				}
				c, err := l.Begin(id, id, q.mb)
				say("begin %s %v %d %v", id, q.update, q.mb, err == nil)
				if err == nil {
					q.claim = c
					requests = append(requests, q)
				}
			case 2:
				if len(requests) > 0 {
					if q := requests[r.IntN(len(requests))]; !q.served {
						serve(q)
					}
				}
			case 3:
				if len(requests) > 0 {
					done(r.IntN(len(requests)))
				}
			case 4:
				say("stop %s", id)
				docker[id].running = false
			case 5:
				looks = append(looks, &look{turn: l.Turn(), id: id, all: r.IntN(4) == 0})
			case 6:
				if len(looks) > 0 {
					if k := looks[r.IntN(len(looks))]; !k.asked {
						inspect(k)
					}
				}
			case 7:
				if len(looks) > 0 {
					tell(r.IntN(len(looks)))
				}
			case 8:
				l.Retry()
				say("retry")
			case 9:
				// Never above modelBudget: a raising that fails halfway may
				// leave the limit above the old budget until Retry.
				mb := 2048 + 256*r.IntN(9)
				was := l.Snapshot().BudgetMB
				lim.use, lim.unknown = 1+r.IntN(2500), r.IntN(8) == 0
				use, unknown := lim.use, lim.unknown
				err := l.SetBudget(mb, true)
				lim.use, lim.unknown = 0, false
				say("set-budget %d, use %d %v: %v", mb, use, unknown, err)
				now, sum := l.Snapshot().BudgetMB, running()
				switch {
				case err != nil && now != was:
					t.Fatalf("seed %d: refused, yet budget %d: %q", seed, now, trace)
				case err == nil && (now != mb || lim.limit+sum > mb):
					t.Fatalf("seed %d: budget %d, limit %d + containers %d: %q", seed, now, lim.limit, sum, trace)
				case err == nil && mb < was && (unknown || 9*lim.limit < 10*use):
					t.Fatalf("seed %d: lowered to %d with %d in use (%v): %q", seed, lim.limit, use, unknown, trace)
				}
			}
			within()
		}
		for len(requests) > 0 {
			done(0)
			within()
		}
		for len(looks) > 0 {
			tell(0)
			within()
		}
		lim.flaky = false
		for _, id := range ids {
			looks = append(looks, &look{turn: l.Turn(), id: id})
			tell(0)
			within()
		}
		l.Retry()
		books, has := map[string]int{}, map[string]int{}
		for _, h := range l.Snapshot().Held {
			books[h.ID] = h.MB
		}
		sum := 0
		for id, c := range docker {
			if c.running {
				has[id] = c.mb
				sum += c.mb
			}
		}
		if fmt.Sprint(books) != fmt.Sprint(has) || lim.limit != l.Snapshot().BudgetMB-sum {
			t.Fatalf("seed %d: books %v, Docker %v, limit %d: %q", seed, books, has, lim.limit, trace)
		}
	}
}
