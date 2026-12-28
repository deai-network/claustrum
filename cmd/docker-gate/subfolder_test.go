package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

// A sandbox rule holds for the folder itself: it has to stay the same one.
func TestTheAgentsSocketKeepsItsFolderOverARestart(t *testing.T) {
	e := newEnv(t)
	a := filepath.Join(e.o.Dir, "a")
	m := e.mustStart()
	if m["socket"] != a+"/d" {
		t.Fatal(m)
	}
	if fi, err := os.Lstat(a); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatal(fi, err)
	}
	if entries, _ := os.ReadDir(a); len(entries) != 1 || entries[0].Name() != "d" {
		t.Error("in a:", entries)
	}
	before := inode(t, a)
	// held open, so that a folder made anew could not get the same number
	held, err := os.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	kill(e.pid())
	e.o.Keep = true
	if m := e.mustStart(); m["socket"] != a+"/d" || inode(t, a) != before {
		t.Error("another folder", m)
	}
	if _, err := unixGet(a+"/d", "/_ping"); err != nil {
		t.Error(err)
	}
	if m := e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10"); m["ok"] != true || exists(a) || exists(e.o.Dir) {
		t.Error("left", m, exists(a), exists(e.o.Dir))
	}
}

func TestASocketFolderThatIsALinkIsRefused(t *testing.T) {
	e := newEnv(t)
	elsewhere := shortDir(t)
	write(t, elsewhere+"/d")
	if err := os.MkdirAll(e.o.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, e.o.Dir+"/a"); err != nil {
		t.Fatal(err)
	}
	if m := e.start(); m["ok"] != false || m["error"] != "dir-refused" {
		t.Fatal(m)
	}
	e.run("end", "--record", e.o.Record, "--grace-s", "0", "--limit-s", "10")
	if !exists(elsewhere + "/d") {
		t.Error("what the link names was touched")
	}
}
