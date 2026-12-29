// builder.go: the task's own image builder, a container that buildx makes.
//
// The names all follow from the label and D, so "end" works by the record
// alone. The builder's settings folder lies beside D, never in it: the agent may
// write there, and D stays closed to it.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// builderName is the name the task's builder has for buildx.
func builderName(label string) string {
	sum := sha256.Sum256([]byte(label))
	return "optio-" + hex.EncodeToString(sum[:4])
}

// builderContainer is what buildx names the container of that builder.
func builderContainer(label string) string { return "buildx_buildkit_" + builderName(label) + "0" }

// builderVolume holds its cache. It has no label.
func builderVolume(label string) string { return builderContainer(label) + "_state" }

// isBuilder says whether c is the image builder of this task's gate, which a
// name alone doesn't make it: it has the label that a gate put on it, or, made
// before there was one, the volume of the builder's cache.
func isBuilder(c Container, label string) bool {
	return c.Name == builderContainer(label) && c.Labels[taskLabel] == label &&
		(c.Labels[builderLabel] == label || slices.Contains(c.Sources, builderVolume(label)))
}

// buildxDir is B, the folder of buildx's settings for this task.
func buildxDir(dir string) string { return dir + "-buildx" }

// makeBuildxDir makes B for a gate in dir, empty unless keep. It is checked as D
// is. With mounted, B is there already and stays the folder it is.
func makeBuildxDir(dir string, keep, mounted bool) error {
	if !keep {
		if err := clearBuildxDir(dir, mounted); err != nil {
			return err
		}
	}
	return makeDir(buildxDir(dir))
}

// clearBuildxDir does away with what B holds. B goes too, unless it is mounted
// elsewhere: a folder made anew under its name would not be seen there.
func clearBuildxDir(dir string, mounted bool) error {
	if !mounted {
		return removeBuildxDir(dir)
	}
	b := buildxDir(dir)
	if checkDir(b) != nil {
		return nil
	}
	empty := func() error {
		entries, err := os.ReadDir(b)
		for _, e := range entries {
			err = errors.Join(err, os.RemoveAll(filepath.Join(b, e.Name())))
		}
		return err
	}
	if empty() == nil {
		return nil
	}
	openToOwner(b)
	return empty()
}

// openToOwner opens the folders below b that were closed against their owner.
func openToOwner(b string) {
	filepath.WalkDir(b, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil
	})
}

// removeBuildxDir removes B with all in it; symlinks are not followed. What is
// there under its name and is no folder of this user was not made by a gate, and
// stays.
func removeBuildxDir(dir string) error {
	b := buildxDir(dir)
	if checkDir(b) != nil {
		return nil
	}
	if os.RemoveAll(b) == nil {
		return nil
	}
	openToOwner(b) // a folder in it may have been closed against its owner
	if err := os.RemoveAll(b); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

const (
	idleLooksToStop = 5 // this many looks in a row without an exec
	idleLookEvery   = time.Minute
	idleGrace       = 5 * time.Second // of the stop
)

// idleLooks counts the looks at which the builder had nothing to do.
type idleLooks struct {
	id string
	n  int
}

// idleBuilder is the container if it is this task's builder, running, with no
// exec: a build holds an exec for as long as it runs.
func (g *Gate) idleBuilder(ctx context.Context, id string) bool {
	c, err := g.Docker.Inspect(ctx, id)
	return err == nil && c != nil && c.Name == builderContainer(g.Label) && g.ours(c) &&
		c.Status == "running" && len(c.ExecIDs) == 0
}

// lookIdle looks once, and stops the builder at the last of idleLooksToStop idle
// looks in a row. No other container is stopped for being idle, no other builder
// of the agent's either.
func (g *Gate) lookIdle(ctx context.Context, idle *idleLooks) {
	id := ""
	for _, h := range g.Ledger.Snapshot().Held {
		if h.Name == builderContainer(g.Label) {
			id = h.ID
		}
	}
	if id != idle.id {
		*idle = idleLooks{id: id}
	}
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dockerWait)
	defer cancel()
	if !g.idleBuilder(ctx, id) {
		idle.n = 0
		return
	}
	if idle.n++; idle.n < idleLooksToStop {
		return
	}
	idle.n = 0
	// no start through the gate goes on meanwhile; a build may have begun
	release := g.hold(id)
	defer release()
	if !g.idleBuilder(ctx, id) {
		return
	}
	if err := g.Docker.Stop(ctx, id, idleGrace); err != nil {
		log.Printf("stopping the idle builder: %v", err)
		return
	}
	// what Docker says now frees the share
	g.lookAt(ctx, id)
}

// stopIdleBuilder looks every so often until ctx ends.
func (g *Gate) stopIdleBuilder(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = idleLookEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	var idle idleLooks
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			g.lookIdle(ctx, &idle)
		}
	}
}
