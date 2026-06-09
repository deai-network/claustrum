package main

import "testing"

func TestABIMeetsFloor(t *testing.T) {
	cases := []struct {
		have, min int
		ok        bool
	}{
		{have: 0, min: 1, ok: false}, // landlock absent/disabled
		{have: 1, min: 1, ok: true},
		{have: 5, min: 1, ok: true},
		{have: 2, min: 3, ok: false},
	}
	for _, c := range cases {
		if got := abiMeetsFloor(c.have, c.min); got != c.ok {
			t.Errorf("abiMeetsFloor(%d,%d)=%v want %v", c.have, c.min, got, c.ok)
		}
	}
}
