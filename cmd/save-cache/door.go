package main

// The door is the unix socket between the half that keeps (outside the view,
// with the key) and the folder's half. Its frames are those of frames.go; the
// types are the door... constants there. Before any answer the keeping half may
// send doorStill any number of times, at least every 10 s while it works, from
// the alive calls of its Store; the folder's half calls its own alive for each
// and takes it for nothing else. doorGone still comes before the first
// doorContent.
//
// The first frame is read with readFrameMax(r, maxTokenFrame). After the right
// token "keep" never hangs up on a client for silence alone: "lay" is rightly
// silent towards the door while tar or the engine is slow.

// runKeep is "keep": it serves the store of h at r.door and writes
// r.out.ready(); when standard input ends (r.in.untilClosed) it finishes the
// store and writes r.out.end(use).
func runKeep(r *run, h Head) error { return errNotBuilt }

// dialDoor is the store behind the door.
func dialDoor(socket, token string) (Store, error) { return nil, errNotBuilt }
