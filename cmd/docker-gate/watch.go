// watch.go: the gate follows what Docker does with the task's containers.
//
// Events by label, each one a Look; at every (re)connection first Of + Recount,
// Stop of the excess with a notice, then the stream; reconnects after 1 s; every
// 5 s Ledger.Retry. An "oom" event gives one notice per container and 10 s.

package main

import "context"

// Look inspects the container, tells the ledger (Seen) and stops what doesn't
// fit. It goes by the status, never by an event's name. The proxy calls it once
// more after a claim is done, since events were passed over meanwhile.
func (g *Gate) Look(ctx context.Context, id string) { panic("not built") }
