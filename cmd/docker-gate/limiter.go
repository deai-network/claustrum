// limiter.go: the agent's limit, through the two commands of its tier.

package main

// NewLimiter runs limitCmd as `sh -c C sh <MB>` (exit 0: set) and usageCmd as
// `sh -c U`, which prints `<memory.current> <file cache>` in bytes (no output:
// 0, no program started yet; another exit: can't be told). A limit that can't be
// set adds the notice "limit-failed" with the wanted MB.
func NewLimiter(limitCmd, usageCmd string, n *Notes) Limiter { panic("not built") }
