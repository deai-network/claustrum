// start.go: "start" clears what an earlier run left and runs "serve"; "serve"
// is the running gate.

package main

// StartOptions are the flags of "start", and of "serve", which "start" runs as
// its own program with serveArgs(o).
type StartOptions struct {
	Record   string // R: the file that says what to clean up (gateRecord)
	Dir      string // D: the gate's folder
	Label    string // the value of the label optio.task
	Upstream string // Docker's real socket
	BudgetMB int
	Builds   string // "refuse" or "count-not"
	LimitCmd string
	UsageCmd string
	Keep     bool // end nothing of an earlier run; what runs is counted
}

// What lies in D.
const (
	agentSocket   = "d"   // the agent's Docker socket
	controlSocket = "c"   // see control.go
	pidFile       = "pid" // serve's pid
	logFile       = "log" // starts, ends and errors only
)

// gateRecord is the content of R, written by "start" before anything else and
// removed by "end" once nothing is left.
type gateRecord struct {
	V        int    `json:"v"` // 1
	Dir      string `json:"dir"`
	Label    string `json:"label"`
	Upstream string `json:"upstream"`
	Program  string `json:"program"` // path of the binary
}

// Start answers a StartAnswer. Errors: no-docker, dir-refused, limit-failed,
// not-ready.
func Start(o StartOptions) (any, error) { panic("not built") }

// Serve first sets the agent's limit to the whole budget (fails: limit-failed),
// then listens on D/d and D/c until it is told to end. When it returns nil,
// main prints {"ok":true}.
func Serve(o StartOptions) error { panic("not built") }
