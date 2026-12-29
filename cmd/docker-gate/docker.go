// docker.go: the few calls of the gate itself to the real Docker (unix socket,
// no version prefix).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// taskLabel marks what was made through a gate; its value names the task.
const taskLabel = "optio.task"

// builderLabel is put beside it on the image builder that a gate with a budget
// lets buildx make; no other container can be given it through a gate.
const builderLabel = "optio.builder"

// Container is what an inspect says. ID is always the full one: requests carry
// names and short ids, the ledger's key is this.
type Container struct {
	ID, Name, Status, Image string
	Labels                  map[string]string
	MemoryMB, ReservationMB int
	AutoRemove              bool
	NeverStarted            bool
	ExecIDs                 []string // the execs that run in it
	Sources                 []string // what its binds and mounts name
	StartedAt               time.Time
	Pid                     int // the first process, on the daemon's machine; 0: none runs
}

// Docker is the real Docker behind the gate. label is the value of the label
// optio.task, as Gate.Label is.
type Docker interface {
	Inspect(ctx context.Context, idOrName string) (*Container, error) // nil, nil: none
	Of(ctx context.Context, label string) ([]Container, error)        // all states, each inspected
	UsedMB(ctx context.Context, id string) (int, error)               // what a running one uses
	Stop(ctx context.Context, id string, grace time.Duration) error
	Remove(ctx context.Context, id string) error                  // force, volumes stay
	Networks(ctx context.Context, label string) ([]string, error) // their ids
	RemoveNetworks(ctx context.Context, label string) error
	RemoveVolume(ctx context.Context, name string) error // not there: no error
	// Events gives the events of the task's containers from the time it returns;
	// the channel is closed when Docker goes, or ctx ends. Action is Docker's
	// without what follows a ":" ("exec_start", "health_status").
	Events(ctx context.Context, label string) (<-chan Event, error)
}

// Event is one event of a container.
type Event struct{ Action, ID, Name string }

// dialUnix connects to a unix socket, whatever address is asked for.
func dialUnix(socket string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
}

type docker struct{ client *http.Client }

// NewDocker talks to the Docker that listens on socket.
func NewDocker(socket string) Docker {
	return docker{&http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: dialUnix(socket)}}}
}

// statusError is an answer of Docker that says no.
type statusError struct {
	status  int
	message string
}

func (e statusError) Error() string { return fmt.Sprintf("docker: %d %s", e.status, e.message) }

// is reports whether err is an answer of Docker with one of these statuses.
func is(err error, statuses ...int) bool {
	var s statusError
	if !errors.As(err, &s) {
		return false
	}
	for _, status := range statuses {
		if s.status == status {
			return true
		}
	}
	return false
}

// call asks Docker. path is not encoded. An answer of 300 or more is a
// statusError; otherwise the caller closes the body.
func (d docker) call(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	var m struct{ Message string }
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	json.Unmarshal(b, &m)
	return nil, statusError{resp.StatusCode, m.Message}
}

// read decodes the answer into out; a nil out: the answer doesn't matter.
func (d docker) read(ctx context.Context, method, path string, query url.Values, out any) error {
	resp, err := d.call(ctx, method, path, query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// megabytes rounds up.
func megabytes(bytes int64) int {
	mb := bytes >> 20
	if bytes&(1<<20-1) != 0 {
		mb++
	}
	return int(mb)
}

func (d docker) Inspect(ctx context.Context, idOrName string) (*Container, error) {
	var in struct {
		ID, Name string
		ExecIDs  []string
		Config   struct {
			Image  string
			Labels map[string]string
		}
		State struct {
			Status    string
			StartedAt time.Time
			Pid       int
		}
		HostConfig struct {
			Memory, MemoryReservation int64
			AutoRemove                bool
			Binds                     []string
			Mounts                    []struct{ Source string }
		}
	}
	err := d.read(ctx, "GET", "/containers/"+idOrName+"/json", nil, &in)
	if is(err, http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if in.ID == "" {
		return nil, errors.New("docker: an inspect without an id")
	}
	var sources []string
	for _, b := range in.HostConfig.Binds {
		source, _, _ := strings.Cut(b, ":")
		sources = append(sources, source)
	}
	for _, m := range in.HostConfig.Mounts {
		sources = append(sources, m.Source)
	}
	return &Container{Sources: sources, ID: in.ID, Name: strings.TrimPrefix(in.Name, "/"), Status: in.State.Status, Image: in.Config.Image,
		Labels: in.Config.Labels, MemoryMB: megabytes(in.HostConfig.Memory),
		ReservationMB: megabytes(in.HostConfig.MemoryReservation), AutoRemove: in.HostConfig.AutoRemove,
		NeverStarted: in.State.StartedAt.IsZero(), Pid: in.State.Pid, ExecIDs: in.ExecIDs, StartedAt: in.State.StartedAt}, nil
}

func labelFilter(label string, more map[string][]string) url.Values {
	f := map[string][]string{"label": {taskLabel + "=" + label}}
	for k, v := range more {
		f[k] = v
	}
	b, _ := json.Marshal(f)
	return url.Values{"filters": {string(b)}}
}

func (d docker) Of(ctx context.Context, label string) ([]Container, error) {
	q := labelFilter(label, nil)
	q.Set("all", "1")
	var list []struct{ ID string }
	if err := d.read(ctx, "GET", "/containers/json", q, &list); err != nil {
		return nil, err
	}
	var out []Container
	for _, one := range list {
		c, err := d.Inspect(ctx, one.ID)
		if err != nil {
			return nil, err
		}
		if c != nil { // else gone since the list
			out = append(out, *c)
		}
	}
	return out, nil
}

// UsedMB is the container's memory less the file cache it can give back, as
// "docker stats" says it.
func (d docker) UsedMB(ctx context.Context, id string) (int, error) {
	var in struct {
		Memory struct {
			Usage int64
			Stats struct {
				InactiveFile      int64 `json:"inactive_file"`       // cgroup v2
				TotalInactiveFile int64 `json:"total_inactive_file"` // v1
			}
		} `json:"memory_stats"`
	}
	q := url.Values{"stream": {"false"}, "one-shot": {"true"}}
	if err := d.read(ctx, "GET", "/containers/"+id+"/stats", q, &in); err != nil {
		return 0, err
	}
	if in.Memory.Usage <= 0 {
		return 0, errors.New("docker: no memory figures")
	}
	cache := max(in.Memory.Stats.InactiveFile, in.Memory.Stats.TotalInactiveFile)
	return megabytes(max(in.Memory.Usage-cache, 0)), nil
}

// Stop: one that is stopped already (304) or gone (404) is no error.
func (d docker) Stop(ctx context.Context, id string, grace time.Duration) error {
	err := d.read(ctx, "POST", "/containers/"+id+"/stop", url.Values{"t": {strconv.Itoa(int(grace / time.Second))}}, nil)
	if is(err, http.StatusNotModified, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d docker) Remove(ctx context.Context, id string) error {
	err := d.read(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"1"}}, nil)
	if is(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d docker) RemoveVolume(ctx context.Context, name string) error {
	err := d.read(ctx, "DELETE", "/volumes/"+name, nil, nil)
	if is(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (d docker) Networks(ctx context.Context, label string) (ids []string, err error) {
	var list []struct{ ID string }
	if err := d.read(ctx, "GET", "/networks", labelFilter(label, nil), &list); err != nil {
		return nil, err
	}
	for _, n := range list {
		ids = append(ids, n.ID)
	}
	return ids, nil
}

// RemoveNetworks tries every one and says what stayed.
func (d docker) RemoveNetworks(ctx context.Context, label string) error {
	ids, err := d.Networks(ctx, label)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := d.read(ctx, "DELETE", "/networks/"+id, nil, nil); err != nil && !is(err, http.StatusNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d docker) Events(ctx context.Context, label string) (<-chan Event, error) {
	resp, err := d.call(ctx, "GET", "/events", labelFilter(label, map[string][]string{"type": {"container"}}))
	if err != nil {
		return nil, err
	}
	out := make(chan Event, 64)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for {
			var in struct {
				Action string
				Actor  struct {
					ID         string
					Attributes map[string]string
				}
			}
			if dec.Decode(&in) != nil {
				return
			}
			action, _, _ := strings.Cut(in.Action, ":")
			select {
			case out <- Event{Action: action, ID: in.Actor.ID, Name: in.Actor.Attributes["name"]}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}
