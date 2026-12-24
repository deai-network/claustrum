package main

import (
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/landlock-lsm/go-landlock/landlock"
)

// The ABI that first has the TCP rules (Linux 6.7).
const tcpABI = 4

// portList is the flag.Value of the repeatable --deny-tcp.
type portList []uint16

func (p *portList) String() string { return fmt.Sprint([]uint16(*p)) }

func (p *portList) Set(v string) error {
	n, err := strconv.ParseUint(v, 10, 16)
	if err != nil || n == 0 {
		return fmt.Errorf("not a TCP port (1 to 65535)")
	}
	*p = append(*p, uint16(n))
	return nil
}

// planDeny is planScope for --deny-tcp. rules says to apply the Landlock rules,
// filter the seccomp filter that closes the ways round them. Without the rules
// there is no filter: it would cost programs and hold nothing.
func planDeny(mode scopeMode, abi int, stderr io.Writer) (rules, filter bool, exitCode int) {
	if mode == scopeOff {
		return false, false, 0
	}
	if abi < tcpABI {
		return false, false, unavailable(mode, "TCP port denial", abi, tcpABI, false, stderr)
	}
	if err := seccompProbe(); err != nil {
		if mode == scopeStrict {
			fmt.Fprintf(stderr, "claustrum: TCP port denial cannot be closed off (%v); refusing to run (strict)\n", err)
			return false, false, exitNoLandlock
		}
		fmt.Fprintf(stderr, "claustrum: MPTCP, TCP fast open, io_uring and 32-bit calls stay open beside the denied ports (%v); continuing without closing them\n", err)
		return true, false, 0
	}
	return true, true, 0
}

// connectRules allow connecting to every TCP port but the denied ones. Landlock
// has only allow rules, one port each, so this is some 65,535 rules.
func connectRules(denied []uint16) []landlock.Rule {
	denied = slices.Sorted(slices.Values(denied))
	rules := make([]landlock.Rule, 0, 1<<16)
	for port := range 1 << 16 {
		if _, ok := slices.BinarySearch(denied, uint16(port)); !ok {
			rules = append(rules, landlock.ConnectTCP(uint16(port)))
		}
	}
	return rules
}
