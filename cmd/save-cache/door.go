package main

// The door is the unix socket between the half that keeps (outside the view,
// with the key) and the folder's half. Its frames are those of frames.go; the
// types are the door... constants there. Before any answer the keeping half may
// send doorStill any number of times, at least every 10 s while it works, from
// the alive calls of its Store; the folder's half calls its own alive for each
// and takes it for nothing else. doorGone still comes before the first
// doorContent.

// runKeep is "keep": it serves the store of h at r.door until standard input
// ends (r.in.untilClosed).
func runKeep(r *run, h Head) error { return errNotBuilt }

// dialDoor is the store behind the door.
func dialDoor(socket, token string) (Store, error) { return nil, errNotBuilt }
