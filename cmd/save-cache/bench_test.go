package main

// What the program costs where a cache or a folder is large. The rows are run
// by hand: go test -run '^$' -bench . -benchtime 1x ./cmd/save-cache

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// processor is the processor time that this process has used.
func processor(b *testing.B) time.Duration {
	var u unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &u); err != nil {
		b.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// manyPacks puts packs of one byte into an agent's folder, as if they had been
// there for a day. They don't go through put: only their number counts.
func manyPacks(t testing.TB, dir, agent string, packs int) {
	t.Helper()
	at := filepath.Join(dir, agent)
	if err := os.MkdirAll(at, 0o700); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	for range packs {
		name := filepath.Join(at, packName())
		if err := os.WriteFile(name, []byte{1}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, yesterday, yesterday); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(at, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkPut is one more pack of 4 MiB where so many lie already: beside, in
// the folders of others, 500 each; own, in the agent's own folder.
func BenchmarkPut(b *testing.B) {
	const packs = 25_000
	run := func(name string, fill func(b *testing.B, dir string)) {
		b.Run(name, func(b *testing.B) {
			dir := testCacheDir(b)
			h := diskHead(testAgent)
			h.Size, h.Limit = 100<<30, 200<<30
			c := mustOpen(b, dir, h)
			fill(b, dir)
			if _, err := c.makeRoom(nobody); err != nil {
				b.Fatal(err)
			}
			a := mustLock(b, c)
			data := make([]byte, packSize)
			began := processor(b)
			b.ResetTimer()
			for range b.N {
				if err := a.put("index", data, nobody); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64((processor(b)-began).Microseconds())/1000/float64(b.N), "cpu-ms/op")
		})
	}
	run("beside=0", func(*testing.B, string) {})
	run(fmt.Sprintf("beside=%d", packs), func(b *testing.B, dir string) {
		for agent := range packs / 500 {
			manyPacks(b, dir, agentNo(agent+1), 500)
		}
	})
	run(fmt.Sprintf("own=%d", packs), func(b *testing.B, dir string) { manyPacks(b, dir, testAgent, packs) })
}

// BenchmarkSmallFiles stores 50,000 files of 1 KB and reads them again, straight
// and through the door; both halves of the door run in this process.
func BenchmarkSmallFiles(b *testing.B) {
	const files, size = 50_000, 1000
	contents, sums := make([][]byte, files), make([]Sum, files)
	for i := range contents {
		contents[i] = noise(uint64(i), size)
		sums[i] = sumOf(string(contents[i]))
	}
	write := func(b *testing.B, s Store) {
		for i, sum := range sums {
			if err := s.Write(sum, size, nobody, bytes.NewReader(contents[i])); err != nil {
				b.Fatal(err)
			}
		}
	}
	read := func(b *testing.B, s Store) {
		for _, sum := range sums {
			if err := s.Read(sum, nobody, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	}
	h := diskHead(testAgent)
	h.Key, h.Size, h.Token = testKey, files*size, testToken
	ways := map[string]func(b *testing.B, dir string) (Store, func()){
		"straight": func(b *testing.B, dir string) (Store, func()) {
			s, err := openStore(dir, h, nobody)
			if err != nil {
				b.Fatal(err)
			}
			return s, func() {}
		},
		"door": func(b *testing.B, dir string) (Store, func()) { return keepFor(b, dir, h) },
	}
	stored := b.TempDir() // for "read": a row's own folder goes at its end
	rounds := 0
	for _, way := range []string{"straight", "door"} {
		dir := ""
		for _, does := range []struct {
			name string
			do   func(*testing.B, Store)
		}{{"write", write}, {"read", read}} {
			b.Run(does.name+"/"+way, func(b *testing.B) {
				var took time.Duration
				for range b.N {
					b.StopTimer()
					if does.name == "write" {
						rounds++
						dir = filepath.Join(stored, fmt.Sprint(rounds), "optio-save-cache", testCache)
						if err := os.MkdirAll(filepath.Dir(filepath.Dir(dir)), 0o700); err != nil {
							b.Fatal(err)
						}
					} else if dir == "" {
						b.Skip("nothing was written")
					}
					s, end := ways[way](b, dir)
					began := processor(b)
					b.StartTimer()
					does.do(b, s)
					if _, err := s.Finish(nobody); err != nil {
						b.Fatal(err)
					}
					b.StopTimer()
					took += processor(b) - began
					end()
					b.StartTimer()
				}
				b.ReportMetric(float64(took.Milliseconds())/float64(b.N), "cpu-ms/op")
			})
		}
	}
}

// keepFor runs "keep" on the cache at dir and gives a store that goes through
// its door.
func keepFor(b *testing.B, dir string, h Head) (Store, func()) {
	in, stdin := io.Pipe()
	lines, out := io.Pipe()
	socket := filepath.Join(shortDir(b), "d")
	code := make(chan int, 1)
	go func() {
		code <- runProgram([]string{"keep", "--cache", dir, "--door", socket}, in, out, nil, io.Discard)
		out.Close()
	}()
	head := testHead()
	head["token"], head["size"] = h.Token, h.Size
	stdin.Write(newInput().head(head).Bytes())
	said := bufio.NewReader(lines)
	if line, err := said.ReadString('\n'); err != nil || line != `{"ready":true}`+"\n" {
		b.Fatal("not ready: ", line, err)
	}
	s, err := dialDoor(socket, h.Token)
	if err != nil {
		b.Fatal(err)
	}
	return s, func() {
		stdin.Close()
		io.Copy(io.Discard, said)
		if n := <-code; n != exitDone {
			b.Fatal("keep ended with ", n)
		}
	}
}
