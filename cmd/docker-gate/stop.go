// stop.go: "stop" and "list", both by the record alone, and the end of the
// image builder, which is the gate's and not the task's.

package main

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

// removeBuilder removes the task's image builder and the volume of its cache.
// removed names the container if there was one, left what could not be removed.
func removeBuilder(ctx context.Context, d Docker, label string) (removed, left []string) {
	name := builderContainer(label)
	c, err := d.Inspect(ctx, name)
	switch {
	case err != nil:
		return nil, []string{name}
	case c != nil && isBuilder(*c, label):
		if err := d.Remove(ctx, c.ID); err != nil {
			return nil, []string{name}
		}
		removed = []string{c.Name}
	}
	if err := d.RemoveVolume(ctx, builderVolume(label)); err != nil {
		left = []string{builderVolume(label)}
	}
	return removed, left
}

// socketGone says that there is no socket at all there any more.
func socketGone(socket string) bool {
	_, err := os.Stat(socket)
	return errors.Is(err, fs.ErrNotExist)
}

// nothingLeft says that Docker answers, and that it has no container and no
// network of the task.
func nothingLeft(ctx context.Context, d Docker, label string) bool {
	all, err := d.Of(ctx, label)
	if err != nil || len(all) > 0 {
		return false
	}
	networks, err := d.Networks(ctx, label)
	return err == nil && len(networks) == 0
}

// removeEarlierBuilders does removeBuilder on every Docker of an earlier run,
// and drops the record of one with nothing left. The others stay: what lies
// there is for "end".
func removeEarlierBuilders(ctx context.Context, record string) (out earlierResult) {
	for _, path := range earlierRecords(record) {
		r, err := readRecord(path)
		if err != nil || socketGone(r.Upstream) {
			continue
		}
		d := NewDocker(r.Upstream)
		removed, left := removeBuilder(ctx, d, r.Label)
		out.ended = append(out.ended, removed...)
		if len(left) == 0 && nothingLeft(ctx, d, r.Label) {
			os.Remove(path)
		}
		for _, l := range left {
			out.left = append(out.left, l+" at "+r.Upstream)
			out.failures = append(out.failures, "could not remove "+l+" at "+r.Upstream)
		}
	}
	return out
}

// Stop ends "serve" and removes the image builder, its volume and buildx's
// folder for it (a kept one is emptied). The task's containers, networks and other volumes stay, and so
// do D, the socket's name and R. It answers a StopAnswer; when Docker can't be
// asked for the builder the error is "no-docker", with "serve" ended all the
// same.
func Stop(record string) (any, error) {
	r, err := readRecord(record)
	if errors.Is(err, fs.ErrNotExist) {
		return StopAnswer{Ended: []string{}, Left: []string{}}, nil
	}
	if err != nil {
		return nil, err
	}
	defer lockRecord(record, lockWait)()
	// what held the lock may have changed it
	if r, err = readRecord(record); errors.Is(err, fs.ErrNotExist) {
		return StopAnswer{Ended: []string{}, Left: []string{}}, nil
	} else if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), clearWait)
	defer cancel()
	endGate(ctx, r.Dir)
	folderErr := clearBuildxDir(r.Dir, r.BuildxKeepDir)

	d := NewDocker(r.Upstream)
	if _, err := d.Inspect(ctx, builderContainer(r.Label)); err != nil {
		return nil, &Failure{Code: "no-docker", Text: "Docker can't be asked for the image builder: " + err.Error()}
	}
	removed, left := removeBuilder(ctx, d, r.Label)
	old := removeEarlierBuilders(ctx, record)
	a := StopAnswer{Ended: append(append([]string{}, removed...), old.ended...),
		Left: append(append([]string{}, left...), old.left...)}
	if folderErr != nil {
		a.Left = append(a.Left, buildxDir(r.Dir))
	}
	return a, nil
}

// listWait is how long "list" may take.
const listWait = 20 * time.Second

// List answers a ListAnswer: all containers of the task but its image builder,
// running or not, on the record's Docker and those of earlier runs. It needs no
// running gate. An error of Docker is "no-docker" with exit 3: a list is whole
// or there is none. A socket of an earlier run that is gone has nothing.
func List(record string) (any, error) {
	a := ListAnswer{Containers: []ListedContainer{}}
	r, err := readRecord(record)
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	records := []gateRecord{r}
	for _, path := range earlierRecords(record) {
		if old, err := readRecord(path); err == nil && !socketGone(old.Upstream) {
			records = append(records, old)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), listWait)
	defer cancel()
	// two records may lead to one Docker
	seen := map[string]bool{}
	for _, one := range records {
		here, err := listed(ctx, NewDocker(one.Upstream), one.Label)
		if err != nil {
			return nil, &Failure{Code: "no-docker", Exit: exitUnseen,
				Text: "Docker does not say which containers there are: " + err.Error()}
		}
		for _, c := range here {
			if !seen[c.ID] {
				seen[c.ID] = true
				a.Containers = append(a.Containers, c)
			}
		}
	}
	slices.SortFunc(a.Containers, func(x, y ListedContainer) int {
		return cmp.Or(cmp.Compare(x.Name, y.Name), cmp.Compare(x.ID, y.ID))
	})
	return a, nil
}

// listed are the containers on one Docker, their memory asked side by side.
func listed(ctx context.Context, d Docker, label string) ([]ListedContainer, error) {
	all, err := d.Of(ctx, label)
	if err != nil {
		return nil, err
	}
	out := []ListedContainer{}
	for _, c := range all {
		if isBuilder(c, label) {
			continue
		}
		l := ListedContainer{ID: c.ID, Name: c.Name, Image: c.Image, State: c.Status}
		if !c.NeverStarted {
			at := c.StartedAt.UTC().Format(time.RFC3339)
			l.StartedAt = &at
		}
		if c.MemoryMB > 0 {
			mb := c.MemoryMB
			l.LimitMB = &mb
		}
		out = append(out, l)
	}
	var wg sync.WaitGroup
	for i := range out {
		if !holdsShare(out[i].State) {
			continue
		}
		wg.Add(1)
		go func(l *ListedContainer) {
			defer wg.Done()
			if mb, err := d.UsedMB(ctx, l.ID); err == nil {
				l.MemoryMB = &mb
			}
		}(&out[i])
	}
	wg.Wait()
	return out, nil
}
