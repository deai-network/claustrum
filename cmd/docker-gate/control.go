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
//	{"cmd":"stop"}                       -> {"ok":true}, then serve ends; the
//	                                        containers are not touched
//
// A socket that can't be asked: error "not-running".

package main

type controlRequest struct {
	Cmd      string `json:"cmd"`
	Since    int    `json:"since,omitempty"`
	BudgetMB int    `json:"budgetMb,omitempty"`
}

// Status answers a StatusAnswer.
func Status(dir string, since int) (any, error) { panic("not built") }

// SetBudget answers a SetBudgetAnswer.
func SetBudget(dir string, mb int) (any, error) { panic("not built") }
