// proxy.go: what the agent's requests meet.

package main

import "net/http"

// Gate is one task's gate.
type Gate struct {
	Ledger   *Ledger
	Docker   Docker
	Label    string // the value of the label optio.task
	Upstream string // Docker's real socket
	Own      string // the gate's own socket, D/d
	Builds   string // "refuse" or "count-not"
	Notes    *Notes
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) { panic("not built") }
