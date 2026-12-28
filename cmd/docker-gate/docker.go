// docker.go: the few calls of the gate itself to the real Docker (unix socket,
// no version prefix).

package main

import (
	"context"
	"time"
)

// Container is what an inspect says. ID is always the full one: requests carry
// names and short ids, the ledger's key is this.
type Container struct {
	ID, Name, Status        string
	Labels                  map[string]string
	MemoryMB, ReservationMB int
	AutoRemove              bool
	NeverStarted            bool
	StartedAt               time.Time
}

// Docker is the real Docker behind the gate.
type Docker interface {
	Inspect(ctx context.Context, idOrName string) (*Container, error) // nil, nil: none
	Of(ctx context.Context, label string) ([]Container, error)        // all states, each inspected
	Stop(ctx context.Context, id string, grace time.Duration) error
	Remove(ctx context.Context, id string) error // force, volumes stay
	RemoveNetworks(ctx context.Context, label string) error
	Events(ctx context.Context, label string) (<-chan Event, error) // closed when Docker goes
}

// Event is one event of a container.
type Event struct{ Action, ID, Name string }

func NewDocker(socket string) Docker { panic("not built") }
