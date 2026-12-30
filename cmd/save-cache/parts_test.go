package main

// The program's parts on each other: the store on the real disk, and what only
// shows when both are there.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// diskFill runs "fill" of the whole folder into the cache at dir, with head
// changed as said.
func diskFill(t *testing.T, dir, folder string, l *listBuilder, head map[string]any) filled {
	t.Helper()
	h := testHead()
	h["size"], h["parts"] = 100<<20, []map[string]any{{"at": ""}}
	for k, v := range head {
		h[k] = v
	}
	code, out, _ := runCmd(newInput().head(h).list(l.gz()), "fill", "--cache", dir, "--folder", folder)
	var line struct {
		End fillEnd `json:"end"`
	}
	if code == exitDone {
		must(t, json.Unmarshal([]byte(out), &line))
	}
	return filled{code, out, line.End}
}

// haveOnDisk says which of these contents the test's agent has in the cache.
func haveOnDisk(t *testing.T, dir string, contents ...string) []bool {
	t.Helper()
	h := diskHead(testAgent)
	h.Key, h.Size = testKey, 100<<20
	s, err := openStore(dir, h, nobody)
	must(t, err)
	var all []bool
	for _, c := range contents {
		var out bytes.Buffer
		err := s.Read(sumOf(c), nobody, &out)
		if err != nil && !errors.Is(err, ErrGone) {
			t.Fatal(err)
		}
		all = append(all, err == nil && out.String() == c)
	}
	finish(t, s)
	return all
}

// TestRewrittenAgentFits with the real disk.
func TestRewrittenAgentFitsOnTheDisk(t *testing.T) {
	const mb = 1 << 20
	old, stays, fresh := string(noise(1, 5*mb)), string(noise(2, mb)), string(noise(3, 5*mb))
	dir, folder := testCacheDir(t), tree(t, map[string]string{"rewritten": old, "stays": stays})
	keepPacks(t, dir, agentNo(1), 50, 9) // 2 MB
	limit := map[string]any{"limit": 10 * mb, "size": 6*mb + 100}
	if got := diskFill(t, dir, folder, listOf().file("rewritten", old).file("stays", stays), limit); !got.end.Kept {
		t.Fatal(got)
	}
	put(t, filepath.Join(folder, "rewritten"), fresh)
	got := diskFill(t, dir, folder, listOf().file("rewritten", fresh).file("stays", stays), limit)
	if got.code != exitDone || !got.end.Kept || got.end.Agents != 2 || got.end.ReadBytes != 5*mb || got.end.Used > 10*mb {
		t.Fatal(got)
	}
	if have := haveOnDisk(t, dir, fresh, stays, old); !slices.Equal(have, []bool{true, true, false}) {
		t.Fatal(have)
	}
}

// A disk that fills up before the shorter index is written is no failure: "fill"
// says that it kept nothing new, and why.
func TestFullDiskWhileDroppingIsAnEnd(t *testing.T) {
	real := statfs
	for _, door := range []bool{false, true} {
		statfs = real
		dir := testCacheDir(t)
		folder := tree(t, map[string]string{"a": "aaaa", "b": "bbbb"})
		if got := diskFill(t, dir, folder, listOf().file("a", "aaaa").file("b", "bbbb"), nil); !got.end.Kept {
			t.Fatal(got)
		}
		put(t, filepath.Join(folder, "c"), "cccc")
		swap(t, &statfs, func(_ int, st *unix.Statfs_t) error {
			*st = unix.Statfs_t{Bsize: 4096, Frsize: 4096}
			return nil
		})
		l := listOf().file("a", "aaaa").file("c", "cccc")
		var got filled
		if door {
			k := keepOn(t, dir, nil)
			got = k.fill(folder, l)
			k.end()
		} else {
			got = diskFill(t, dir, folder, l, nil)
		}
		if got.code != exitDone || got.end.Kept || got.end.Why != "disk-full" {
			t.Errorf("door %v: %+v", door, got)
		}
		if have := haveOnDisk(t, dir, "aaaa", "cccc"); !slices.Equal(have, []bool{true, false}) {
			t.Errorf("what is there, door %v: %v", door, have)
		}
	}
}

// Packs that fill the limit to its brim leave no room for the index: the newest
// pack of this session goes for it, and the older ones stay and are named.
func TestPacksToTheBrimLeaveRoomForTheIndex(t *testing.T) {
	a, b := string(noise(1, packSize)), string(noise(2, packSize))
	folder := tree(t, map[string]string{"a": a, "b": b})
	l := listOf().file("a", a).file("b", b)
	dir := testCacheDir(t)
	if got := diskFill(t, dir, folder, l, nil); !got.end.Kept {
		t.Fatal(got)
	}
	used := takenBelow(dir)
	dir = testCacheDir(t)
	got := diskFill(t, dir, folder, l, map[string]any{"limit": used - 1, "size": used - 5000})
	if got.code != exitDone || got.end.Kept || got.end.Why != "no-room" {
		t.Fatal(got)
	}
	if have := haveOnDisk(t, dir, a, b); !slices.Equal(have, []bool{true, false}) {
		t.Fatal(have)
	}
}

// Another session makes something in the folder in the moment before the
// deletion's last step: then the deletion begins once more.
func TestDeleteBeginsAgainWhenSomethingCame(t *testing.T) {
	dir := testCacheDir(t)
	keepPacks(t, dir, agentNo(1), 2, 1)
	came := 0
	real := unlinkAt
	swap(t, &unlinkAt, func(at int, name string, flags int) error {
		if name == testCache && came < 2 {
			came++
			put(t, filepath.Join(dir, strings.Repeat("b", 32), "used"), "")
		}
		return real(at, name, flags)
	})
	if code, out, _ := runCmd(strings.NewReader(""), "delete", "--cache", dir); code != exitDone || out != `{"end":{}}`+"\n" {
		t.Fatal(code, out)
	}
	if _, err := os.Lstat(dir); came != 2 || !errors.Is(err, os.ErrNotExist) {
		t.Fatal(came, err)
	}
}

// All agents of a machine that dials in share one cache: a client that has the
// token of one and takes no answers doesn't hold the others up.
func TestClientThatReadsNothingHoldsNoOtherAgentUp(t *testing.T) {
	swap(t, &doorTaken, 100*time.Millisecond)
	swap(t, &doorEvery, 0)
	swap(t, &aliveEvery, 0)
	swap(t, &cacheWait, 2*time.Second)
	dir := testCacheDir(t)
	k := keepOn(t, dir, nil)
	c, err := net.Dial("unix", k.socket)
	must(t, err)
	var talking sync.WaitGroup
	background(&talking, func() {
		writeFrame(c, doorToken, []byte(testToken))
		for i := 0; ; i++ {
			b := fmt.Sprint(i)
			for _, f := range []struct {
				typ     byte
				payload []byte
			}{{doorWrite, writeHead(sumOf(b), uint64(len(b)))}, {doorContent, []byte(b)}, {doorContentEnd, nil}, {doorDrop, nil}} {
				if writeFrame(c, f.typ, f.payload) != nil {
					return // hung up on
				}
			}
		}
	})
	h := diskHead(agentNo(2))
	h.Key, h.Size = testKey, 100<<20
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		s, err := openStore(dir, h, nobody)
		if err != nil {
			t.Error(err)
			break
		}
		write(t, s, noise(rand.Uint64(), 1000))
		finish(t, s)
	}
	c.Close()
	talking.Wait()
	k.end()
}
