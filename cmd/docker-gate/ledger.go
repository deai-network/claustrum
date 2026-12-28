// ledger.go: who holds how much of the task's budget.

package main

import "time"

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
// Begin, Seen and Recount.

// Ledger is safe for simultaneous calls.
type Ledger struct{}

// Claim is held by a request that starts, restarts, unpauses or resizes, from
// before Docker is asked until it has answered. While a claim is open, no event
// and no recount frees that id's share.
type Claim struct{}

// Snapshot is the ledger at one moment.
type Snapshot struct {
	BudgetMB, AgentMB int
	Held              []Held
}

func NewLedger(budgetMB int, lim Limiter) *Ledger { panic("not built") }

// DefaultMB is the limit of a container that names none.
func (l *Ledger) DefaultMB(reservationMB int) int { panic("not built") }

// CanEverFit refuses (*Refusal) what would not fit with nothing else held.
func (l *Ledger) CanEverFit(mb int) error { panic("not built") }

// Begin claims mb for the container, or refuses (*Refusal). A new share or a
// larger one: the agent's limit goes down first.
func (l *Ledger) Begin(id, name string, mb int) (*Claim, error) { panic("not built") }

// Done ends the claim. Not ok: back to what was before Begin (a share held
// before stays). Ok and smaller than before: only now the agent's limit goes up.
func (c *Claim) Done(ok bool) { panic("not built") }

// Seen takes what an inspect says: holds and no share yet: taken through the
// same test, *Refusal when it doesn't fit; not holds: freed.
func (l *Ledger) Seen(h Held, holds bool) error { panic("not built") }

// Recount takes the containers that hold now: held ones stay, gone ones are
// freed, new ones go through the same test, oldest first; what doesn't fit is
// returned.
func (l *Ledger) Recount(now []Held) (excess []Held) { panic("not built") }

// SetBudget changes the budget, or refuses (*Refusal, code "held").
func (l *Ledger) SetBudget(mb int) error { panic("not built") }

func (l *Ledger) Snapshot() Snapshot { panic("not built") }

// Retry repeats a SetAgentMB that failed.
func (l *Ledger) Retry() { panic("not built") }
