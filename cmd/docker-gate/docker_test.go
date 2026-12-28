package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestInspect(t *testing.T) {
	f := newFakeDocker(t)
	d := NewDocker(f.socket)
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	id := f.add(fakeContainer{Name: "db", Status: "running", Memory: 64<<20 + 1, Reservation: 32 << 20,
		AutoRemove: true, StartedAt: at, Labels: map[string]string{"a": "b"}})
	for _, ref := range []string{id, "db", id[:12]} {
		c, err := d.Inspect(ctx, ref)
		if err != nil || c == nil || c.ID != id || c.Name != "db" || c.Status != "running" || c.MemoryMB != 65 ||
			c.ReservationMB != 32 || !c.AutoRemove || c.NeverStarted || !c.StartedAt.Equal(at) || c.Labels["a"] != "b" {
			t.Fatalf("%+v %v", c, err)
		}
	}
	f.add(fakeContainer{Name: "new"})
	if c, err := d.Inspect(ctx, "new"); err != nil || !c.NeverStarted {
		t.Errorf("%+v %v", c, err)
	}
	for _, ref := range []string{"none", "x?y", "a b"} {
		if c, err := d.Inspect(ctx, ref); c != nil || err != nil {
			t.Errorf("%s: %+v %v", ref, c, err)
		}
	}
	f.fail("GET", "/containers/*/json", 500, "boom")
	if _, err := d.Inspect(ctx, "db"); err == nil {
		t.Error("an error is not 'none'")
	}
}

func TestOfStopRemoveAndNetworks(t *testing.T) {
	f := newFakeDocker(t)
	d := NewDocker(f.socket)
	ctx := context.Background()
	ours := map[string]string{"optio.task": "t"}
	a := f.add(fakeContainer{Name: "a", Status: "running", Memory: 1 << 30, Labels: ours})
	b := f.add(fakeContainer{Name: "b", Labels: ours})
	f.add(fakeContainer{Name: "other", Labels: map[string]string{"optio.task": "u"}})
	all, err := d.Of(ctx, "t")
	if err != nil || len(all) != 2 || all[0].ID != a || all[0].MemoryMB != 1024 || all[1].ID != b {
		t.Fatalf("%+v %v", all, err)
	}
	if err := d.Stop(ctx, a, 3*time.Second); err != nil || f.get(a).Status != "exited" {
		t.Error(err)
	}
	if r := f.requestsTo("POST", "/containers/*/stop"); r[0].Query.Get("t") != "3" {
		t.Error(r[0].Query)
	}
	if err := d.Stop(ctx, a, 0); err != nil {
		t.Error("a stopped one: ", err)
	}
	if err := d.Remove(ctx, a); err != nil || f.get(a).Status != "" {
		t.Error(err)
	}
	if r := f.requestsTo("DELETE", "/containers/*"); r[0].Query.Get("force") != "1" || r[0].Query.Get("v") != "" {
		t.Error(r[0].Query)
	}
	if d.Remove(ctx, a) != nil || d.Stop(ctx, a, 0) != nil {
		t.Error("a gone one is no error")
	}
	for _, body := range []string{`{"Name":"mine","Labels":{"optio.task":"t"}}`, `{"Name":"not"}`} {
		resp, err := f.client().Post("http://docker/networks/create", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if err := d.RemoveNetworks(ctx, "t"); err != nil || len(f.networks) != 1 || f.networks[0].Name != "not" {
		t.Error(err, f.networks)
	}
}

func TestEvents(t *testing.T) {
	f := newFakeDocker(t)
	d := NewDocker(f.socket)
	a := f.add(fakeContainer{Name: "a", Labels: map[string]string{"optio.task": "t"}})
	o := f.add(fakeContainer{Name: "o"})
	events, err := d.Events(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	f.start(o)
	f.start(a)
	next := func() (Event, bool) {
		select {
		case e, ok := <-events:
			return e, ok
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
			return Event{}, false
		}
	}
	if e, _ := next(); e != (Event{Action: "start", ID: a, Name: "a"}) {
		t.Errorf("%+v", e)
	}
	f.down()
	if _, ok := next(); ok {
		t.Error("not closed")
	}
	if _, err := d.Events(context.Background(), "t"); err == nil {
		t.Error("Docker is away")
	}
}

func TestEventsEndWithTheirContext(t *testing.T) {
	f := newFakeDocker(t)
	ctx, cancel := context.WithCancel(context.Background())
	events, err := NewDocker(f.socket).Events(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Error("not closed")
	}
}
