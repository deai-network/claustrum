// limiter.go: the agent's limit, through the two commands of its tier.

package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// commandLimit is how long each of the two commands may take.
var commandLimit = 10 * time.Second

// NewLimiter runs limitCmd as `sh -c C sh <MB>` (exit 0: set) and usageCmd as
// `sh -c U`, which prints `<memory.current> <file cache>` in bytes (no output:
// 0, no program started yet; another exit: can't be told). A limit that can't be
// set adds the notice "limit-failed" with the wanted MB.
func NewLimiter(limitCmd, usageCmd string, n *Notes) Limiter {
	return &commandLimiter{limitCmd, usageCmd, n}
}

type commandLimiter struct {
	limitCmd, usageCmd string
	notes              *Notes
}

// shell runs `sh -c args...` and returns what it printed. After commandLimit the
// whole process group is killed, so that nothing keeps changing the limit later.
func shell(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-c"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second // something outside the group may hold the output
	out, err := cmd.Output()
	return string(out), err
}

func (c *commandLimiter) SetAgentMB(mb int) error {
	_, err := shell(c.limitCmd, "sh", strconv.Itoa(mb))
	if err != nil {
		c.notes.Add("limit-failed", "", mb)
		return fmt.Errorf("limit command: %w", err)
	}
	return nil
}

func (c *commandLimiter) UseMB() (int, error) {
	out, err := shell(c.usageCmd)
	if err != nil {
		return 0, fmt.Errorf("usage command: %w", err)
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return 0, nil
	}
	if len(f) != 2 {
		return 0, errors.New("usage command: not two numbers")
	}
	current, err1 := strconv.ParseUint(f[0], 10, 63)
	cache, err2 := strconv.ParseUint(f[1], 10, 63)
	if err1 != nil || err2 != nil {
		return 0, errors.New("usage command: not two numbers")
	}
	used := current - min(cache, current)
	const mib = 1 << 20
	mb := used / mib
	if used%mib != 0 {
		mb++
	}
	return int(mb), nil
}
