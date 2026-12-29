// control.go: status and set-budget, asked of the running gate.
//
// The control socket is D/c. A connection carries one request, a single line of
// JSON ending in "\n" (controlRequest), and one answer, a single line of JSON
// ending in "\n", then it is closed. The answer is the line the command prints
// (answerLine): {"ok":true,...} or {"ok":false,"error":"<code>","text":"...",...}.
//
//	{"cmd":"status","since":3}          -> StatusAnswer
//	{"cmd":"set-budget","budgetMb":4096} -> SetBudgetAnswer; errors held (with
//	                                        "containersMb"), limit-failed
//	{"cmd":"set-budget","budgetMb":4096,"keepUse":true}
//	                                     -> the same, and errors no-room,
//	                                        use-unknown: see Ledger.SetBudget
//	{"cmd":"stop"}                       -> {"ok":true}, then serve ends; the
//	                                        containers are not touched. The
//	                                        connection closes when serve's
//	                                        process has gone.
//
// A gate that only counts answers status with "budgetMb" and "agentMb" null and
// asks Docker what runs (error no-docker); "mb" is 0 for a container without a
// limit. set-budget: error "no-budget".
//
// A socket that can't be asked: error "not-running".

package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"time"
)

type controlRequest struct {
	Cmd      string `json:"cmd"`
	Since    int    `json:"since,omitempty"`
	BudgetMB int    `json:"budgetMb,omitempty"`
	KeepUse  bool   `json:"keepUse,omitempty"`
}

const (
	askWait     = 25 * time.Second // for an answer; set-budget runs the limit command
	requestWait = 2 * time.Second  // for a request to arrive
)

// serveControl answers on the control socket until l is closed. stop ends serve.
func serveControl(l net.Listener, g *Gate, stop func()) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go g.control(c, stop)
	}
}

func (g *Gate) control(c net.Conn, stop func()) {
	c.SetReadDeadline(time.Now().Add(requestWait))
	var q controlRequest
	line, err := bufio.NewReader(io.LimitReader(c, 4096)).ReadBytes('\n')
	if err != nil || json.Unmarshal(line, &q) != nil {
		c.Close()
		return
	}
	c.SetWriteDeadline(time.Now().Add(askWait))
	if q.Cmd == "stop" {
		c.Write(answerLine(nil, nil))
		stop()
		select {} // the connection closes when the process ends
	}
	defer c.Close()
	c.Write(answerLine(g.answer(q)))
}

func (g *Gate) answer(q controlRequest) (any, error) {
	switch q.Cmd {
	case "status":
		if g.Ledger == nil {
			return g.counted(q.Since)
		}
		s := g.Ledger.Snapshot()
		slices.SortFunc(s.Held, func(a, b Held) int { return cmp.Compare(a.Name, b.Name) })
		a := StatusAnswer{BudgetMB: &s.BudgetMB, AgentMB: &s.AgentMB, Containers: []ContainerLine{},
			Notices: g.Notes.Since(q.Since)}
		for _, h := range s.Held {
			a.Containers = append(a.Containers, ContainerLine{Name: h.Name, MB: h.MB, State: h.State})
		}
		return a, nil
	case "set-budget":
		if g.Ledger == nil {
			return nil, &Failure{Code: noBudget, Text: "optio: this gate counts only: it has no memory budget to change"}
		}
		if err := g.Ledger.SetBudget(q.BudgetMB, q.KeepUse); err != nil {
			var r *Refusal
			if !errors.As(err, &r) {
				return nil, &Failure{Code: "limit-failed", Text: err.Error()}
			}
			if r.Code != "held" {
				return nil, r
			}
			sum := 0
			for _, h := range g.Ledger.Snapshot().Held {
				sum += h.MB
			}
			return nil, &Failure{Code: r.Code, Text: r.Text, Extra: map[string]any{"containersMb": sum}}
		}
		return SetBudgetAnswer{AgentMB: g.Ledger.Snapshot().AgentMB}, nil
	}
	return nil, &Failure{Code: "failed", Text: "unknown request"}
}

// counted is status without a budget: what runs, as Docker says it now.
func (g *Gate) counted(since int) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerWait)
	defer cancel()
	all, err := g.Docker.Of(ctx, g.Label)
	if err != nil {
		return nil, &Failure{Code: "no-docker", Text: err.Error()}
	}
	a := StatusAnswer{Containers: []ContainerLine{}, Notices: g.Notes.Since(since)}
	for _, c := range all {
		if holdsShare(c.Status) {
			a.Containers = append(a.Containers, ContainerLine{Name: c.Name, MB: c.MemoryMB, State: c.Status})
		}
	}
	slices.SortFunc(a.Containers, func(x, y ContainerLine) int { return cmp.Compare(x.Name, y.Name) })
	return a, nil
}

// ask sends one request to the gate of dir and reads its answer line into the
// map. The connection is returned open.
func ask(dir string, q controlRequest, wait time.Duration) (map[string]json.RawMessage, net.Conn, error) {
	notRunning := func(err error) error {
		return &Failure{Code: "not-running", Text: "no gate answers: " + err.Error()}
	}
	// D lies in /tmp under a name that can be guessed: whoever else made it is
	// not to be believed
	if err := privateDir(dir); err != nil {
		return nil, nil, notRunning(err)
	}
	c, err := net.DialTimeout("unix", filepath.Join(dir, controlSocket), wait)
	if err != nil {
		return nil, nil, notRunning(err)
	}
	c.SetDeadline(time.Now().Add(wait))
	b, _ := json.Marshal(q)
	var line []byte
	if _, err = c.Write(append(b, '\n')); err == nil {
		line, err = bufio.NewReader(c).ReadBytes('\n')
	}
	var m map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(line, &m)
	}
	if err != nil {
		c.Close()
		return nil, nil, notRunning(err)
	}
	return m, c, nil
}

// askInto asks and fills answer, or returns the gate's error.
func askInto(dir string, q controlRequest, answer any) error {
	m, c, err := ask(dir, q, askWait)
	if err != nil {
		return err
	}
	c.Close()
	whole, _ := json.Marshal(m)
	if string(m["ok"]) == "true" {
		return json.Unmarshal(whole, answer)
	}
	f := &Failure{Extra: map[string]any{}}
	json.Unmarshal(m["error"], &f.Code)
	json.Unmarshal(m["text"], &f.Text)
	for k, v := range m {
		if k != "ok" && k != "error" && k != "text" {
			f.Extra[k] = v
		}
	}
	return f
}

// Status answers a StatusAnswer.
func Status(dir string, since int) (any, error) {
	var a StatusAnswer
	if err := askInto(dir, controlRequest{Cmd: "status", Since: since}, &a); err != nil {
		return nil, err
	}
	return a, nil
}

// SetBudget answers a SetBudgetAnswer.
func SetBudget(dir string, mb int, keepUse bool) (any, error) {
	var a SetBudgetAnswer
	if err := askInto(dir, controlRequest{Cmd: "set-budget", BudgetMB: mb, KeepUse: keepUse}, &a); err != nil {
		return nil, err
	}
	return a, nil
}
