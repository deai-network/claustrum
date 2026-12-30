package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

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
//
// Most files are small, and a round trip for each would cost more than the rest
// of the work. So the folder's half sends small requests in groups and then takes
// their answers. The keeping half needs to know nothing of it: it serves one
// frame after the other, and answers in that order. A group is so small that all
// its answers have their room in the socket. So none waits for the folder's half,
// however slow "tar" is (see doorTaken).
//
// Neither half trusts the other: every length and count has its bound, and so
// has every wait but the keeping half's for a client that has shown the token,
// which ends with "keep" itself.

var (
	// doorTokenWait is how long a client has to show the token.
	doorTokenWait = 5 * time.Second
	// doorAnswerAtMost is how long signs of life alone are waited through.
	doorAnswerAtMost = time.Hour
	// maxNamed is the checksums to keep that one "D" can have before it: as many
	// as a list can name.
	maxNamed = maxEntries
	// doorEvery is the least time between two signs of life of one request. A
	// client that does not read is not filled up with them.
	doorEvery = time.Second
	// doorTaken is how long a sign of life or an answer may wait for the client
	// to take it: a sign is given with the cache's lock held.
	doorTaken = time.Second
)

const (
	maxSums     = 8192 // checksums in one frame
	maxUnproven = 16   // clients that have not yet shown the token

	// doorBuffer is what each half gathers before it sends, and takes in at once.
	doorBuffer = 64 << 10
	// sentWhole is the longest file that goes out in a group: the frames around it
	// have their room in the buffer too.
	sentWhole  = doorBuffer - framesRoom
	framesRoom = 1 << 10
	// groupMost is the files in a group that is written; one that is read has at
	// most readMost, with readBytes of contents.
	groupMost = 64
	readMost  = 16
	readBytes = 48 << 10
)

// keepStore is the store that "keep" serves; tests put a memStore here.
var keepStore = openStore

// runKeep is "keep": it serves the store of h at r.door and writes
// r.out.ready(); when standard input ends (r.in.untilClosed) it finishes the
// store and writes r.out.end(use).
func runKeep(r *run, h Head) error {
	if len(h.Token) > maxTokenFrame {
		return badInput("the head: the token is too long")
	}
	// Listen does not replace what is there, and Close removes the socket.
	l, err := net.Listen("unix", r.door)
	if err != nil {
		return ioFailed("cannot make the door", err)
	}
	d := &door{
		listener: l, token: []byte(h.Token), done: make(chan struct{}),
		place: make(chan struct{}, 1), clients: map[net.Conn]bool{},
		open: func(alive func()) (Store, error) { return keepStore(r.cache, h, alive) },
	}
	// opened before anybody is let in: a busy or unusable cache is told now
	if d.store, err = d.open(nobody); err != nil {
		l.Close()
		return err
	}
	d.wg.Add(1)
	go d.accept()
	err = r.out.ready()
	if err == nil {
		err = r.in.untilClosed()
	}
	use, ended := d.close()
	if err == nil {
		err = ended
	}
	if err != nil {
		return err
	}
	return r.out.end(use)
}

// door is the keeping half.
type door struct {
	listener net.Listener
	token    []byte
	done     chan struct{}
	wg       sync.WaitGroup
	place    chan struct{} // held by the one client that is served

	open  func(alive func()) (Store, error)
	store Store // nil after "F"; only of who holds place
	use   Use   // of the last store that was finished
	ended error // why finishing it failed

	mu       sync.Mutex
	closed   bool
	clients  map[net.Conn]bool
	unproven []net.Conn // oldest first
}

// close hangs up on all, waits for what is under way and ends the store.
func (d *door) close() (Use, error) {
	d.mu.Lock()
	d.closed = true
	close(d.done)
	d.listener.Close()
	for c := range d.clients {
		c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
	if d.store != nil {
		d.finish(nobody)
	}
	return d.use, d.ended
}

func (d *door) finish(alive func()) (Use, error) {
	d.use, d.ended = d.store.Finish(alive)
	d.store = nil
	return d.use, d.ended
}

func (d *door) accept() {
	defer d.wg.Done()
	for {
		c, err := d.listener.Accept()
		if err != nil {
			select {
			case <-d.done:
				return
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			c.Close()
			return
		}
		// Too many without the token: the oldest goes. Who has it shows it
		// at once, so the others cannot keep it out.
		if len(d.unproven) >= maxUnproven {
			d.unproven[0].Close()
			d.unproven = d.unproven[1:]
		}
		d.unproven = append(d.unproven, c)
		d.clients[c] = true
		d.wg.Add(1)
		d.mu.Unlock()
		go d.client(c)
	}
}

func (d *door) client(c net.Conn) {
	defer d.wg.Done()
	defer func() {
		c.Close()
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.clients, c)
		d.proven(c)
	}()
	ok := d.hasToken(c)
	d.mu.Lock()
	d.proven(c)
	d.mu.Unlock()
	if !ok {
		return
	}
	select {
	case d.place <- struct{}{}:
	case <-d.done:
		return
	}
	defer func() { <-d.place }()
	d.serve(newPeer(c))
}

// proven takes c out of those that wait to show the token; d.mu is held.
func (d *door) proven(c net.Conn) {
	if i := slices.Index(d.unproven, c); i >= 0 {
		d.unproven = slices.Delete(d.unproven, i, i+1)
	}
}

// hasToken reads the first frame, of a limit of its own.
func (d *door) hasToken(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(doorTokenWait))
	typ, b, err := readFrameMax(c, maxTokenFrame)
	c.SetReadDeadline(time.Time{}) // from here on silence is no reason
	return err == nil && typ == doorToken && subtle.ConstantTimeCompare(b, d.token) == 1
}

// peer is the client that has the place.
type peer struct {
	c     net.Conn
	in    *bufio.Reader
	mu    sync.Mutex    // one frame at a time
	out   *bufio.Writer // the last part of contents waits here, and what answer leaves
	part  bool          // contents wait there
	still time.Time     // of the last sign of life of this request
	gone  bool          // it was hung up on: nothing more is sent
}

func newPeer(c net.Conn) *peer {
	return &peer{c: c, in: bufio.NewReaderSize(c, doorBuffer), out: bufio.NewWriterSize(c, doorBuffer)}
}

func (p *peer) next() (byte, []byte, error) {
	typ, b, err := readFrame(p.in)
	p.mu.Lock()
	p.still = time.Time{}
	p.mu.Unlock()
	return typ, b, err
}

func (p *peer) send(typ byte, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.write(typ, payload, true)
}

// answer is send for the end of an answer. When the client has already sent more,
// it goes out with the next one: who has begun a request sends it whole before it
// waits for anything.
func (p *peer) answer(typ byte, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.write(typ, payload, p.in.Buffered() == 0)
}

// write sends a frame; p.mu is held. Contents may wait for as long as the client
// likes: "lay" takes none while tar is slow. Anything else it takes at once, or
// it is hung up on for good, since half of the frame may have gone out. A sign of
// life takes contents that still wait along, and they have no longer than it: it
// is given with the cache's lock held.
func (p *peer) write(typ byte, payload []byte, now bool) error {
	if p.gone {
		return errHangUp
	}
	p.c.SetWriteDeadline(time.Time{})
	var err error
	if typ == doorContent || typ == doorContentEnd {
		p.part = true
	} else {
		if p.part && typ != doorStill {
			err = p.out.Flush() // as patient as contents are
		}
		p.c.SetWriteDeadline(time.Now().Add(doorTaken))
	}
	if err == nil {
		err = putFrame(p.out, typ, payload)
	}
	if err == nil && now && typ != doorContent {
		err = p.out.Flush()
	}
	p.part = p.part && p.out.Buffered() > 0
	if err != nil {
		p.gone = true
		p.c.Close()
	}
	return err
}

// alive sends a sign of life; a client that is gone is seen at the next read.
func (p *peer) alive() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.still) >= doorEvery {
		p.still = time.Now()
		p.write(doorStill, nil, true)
	}
}

var errHangUp = errors.New("hang up")

// serve answers one client until it is done, gone or wrong.
func (d *door) serve(p *peer) {
	var named []Sum
	for {
		typ, b, err := p.next()
		if err != nil || !placed(typ, len(b)) || typ == doorDrop && len(b) == 1 && b[0] != dropKeeps {
			return
		}
		if d.store == nil {
			if d.store, err = d.open(p.alive); err != nil {
				return
			}
		}
		switch typ {
		case doorHave:
			err = d.have(p, sumsOf(b))
		case doorRead:
			err = d.read(p, Sum(b))
		case doorWrite:
			err = d.write(p, Sum(b[:32]), binary.BigEndian.Uint64(b[32:]))
		case doorName:
			if len(named)+len(b)/32 > maxNamed {
				return
			}
			named = append(named, sumsOf(b)...)
		case doorDrop:
			if err = d.store.Drop(named, len(b) == 0, p.alive); err == nil {
				err = p.send(doorDropped, nil)
			}
			named = nil
		case doorFinish:
			use, err := d.finish(p.alive)
			if err != nil {
				return
			}
			if answer, err := json.Marshal(use); err == nil {
				p.send(doorUse, answer)
			}
			return
		}
		if err != nil {
			return
		}
	}
}

// placed says whether a client may send a frame of this type and length here.
func placed(typ byte, n int) bool {
	switch typ {
	case doorHave, doorName:
		return n%32 == 0 && n <= 32*maxSums
	case doorRead:
		return n == 32
	case doorWrite:
		return n == 40
	case doorDrop:
		return n <= 1
	case doorFinish:
		return n == 0
	}
	return false
}

func sumsOf(b []byte) []Sum {
	sums := make([]Sum, len(b)/32)
	for i := range sums {
		sums[i] = Sum(b[32*i:])
	}
	return sums
}

func (d *door) have(p *peer, sums []Sum) error {
	have, err := d.store.Have(sums)
	if err != nil || len(have) != len(sums) {
		return errHangUp
	}
	answer := make([]byte, len(have))
	for i, there := range have {
		if there {
			answer[i] = 1
		}
	}
	return p.send(doorHaveAnswer, answer)
}

func (d *door) read(p *peer, sum Sum) error {
	w := &contentWriter{send: p.send}
	err := d.store.Read(sum, p.alive, w)
	switch {
	case err == nil:
		return p.answer(doorContentEnd, nil)
	case errors.Is(err, ErrGone) && !w.sent:
		return p.answer(doorGone, nil)
	}
	return err
}

func (d *door) write(p *peer, sum Sum, size uint64) error {
	if size > 1<<62 {
		return errHangUp
	}
	// one byte more than said is let through: the store sees that it is too much
	r := &contentReader{next: func() (byte, []byte, error) { return readFrame(p.in) }, left: int64(size) + 1}
	err := d.store.Write(sum, int64(size), p.alive, r)
	var answer byte
	switch {
	case r.err != nil:
		return r.err
	case err == nil:
		answer = doorKept
	case errors.Is(err, ErrFull):
		answer = doorFull
	case errors.Is(err, ErrWrong):
		answer = doorWrong
	default:
		return err
	}
	if r.done {
		return p.answer(answer, nil)
	}
	// the answer first: "no room" is told while the client still sends
	if err := p.send(answer, nil); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, r)
	return err
}

// contentWriter sends contents as "C" frames.
type contentWriter struct {
	send func(byte, []byte) error
	sent bool
}

func (w *contentWriter) Write(b []byte) (int, error) {
	n := 0
	for piece := range slices.Chunk(b, maxFrame) {
		w.sent = true
		if err := w.send(doorContent, piece); err != nil {
			return n, err
		}
		n += len(piece)
	}
	return n, nil
}

// contentReader is the contents of a "W", up to its "c". Its errors are never
// io.EOF, so that a store takes nothing half.
type contentReader struct {
	next func() (byte, []byte, error)
	left int64
	buf  []byte
	done bool
	err  error
}

func (r *contentReader) Read(b []byte) (int, error) {
	for len(r.buf) == 0 {
		switch {
		case r.err != nil:
			return 0, r.err
		case r.done:
			return 0, io.EOF
		}
		typ, p, err := r.next()
		switch {
		case err == nil && typ == doorContent && len(p) > 0 && int64(len(p)) <= r.left:
			r.buf, r.left = p, r.left-int64(len(p))
		case err == nil && typ == doorContentEnd && len(p) == 0:
			r.done = true
		default:
			r.err = errHangUp
		}
	}
	n := copy(b, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// doorStore is the folder's half. After the first failure it stays failed.
type doorStore struct {
	c     net.Conn
	in    *bufio.Reader
	out   *bufio.Writer
	piece []byte // for contents on their way, made once

	// At most one of these two is not empty: the small files of the group, some
	// still in out, whose answers weren't taken; and what was asked for ahead.
	written int
	asked   []Sum
	list    List // of foretell, with next: what isn't asked for yet
	next    []int

	mu  sync.Mutex // err, sentAt and the read deadline, while Write sends
	err error
	// sentAt is when the request under way was sent whole; zero while the
	// contents of a "W" still go out.
	sentAt time.Time
}

// dialDoor is the store behind the door. A wrong token is seen at the first
// request: the door hangs up.
func dialDoor(socket, token string) (Store, error) {
	c, err := net.DialTimeout("unix", socket, silence)
	if err != nil {
		return nil, ioFailed("cannot reach the keeping half", err)
	}
	return newDoorStore(c, token)
}

// newDoorStore is the store behind the door that c leads to.
func newDoorStore(c net.Conn, token string) (Store, error) {
	s := &doorStore{c: c, in: bufio.NewReaderSize(c, doorBuffer), out: bufio.NewWriterSize(c, doorBuffer)}
	if err := s.send(doorToken, []byte(token)); err != nil {
		c.Close()
		return nil, err
	}
	return s, nil
}

// fail gives the door up.
func (s *doorStore) fail(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = gaveUp("broken-off", text)
		s.c.Close()
	}
	return s.err
}

func (s *doorStore) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *doorStore) send(typ byte, payload []byte) error {
	if err := s.failed(); err != nil {
		return err
	}
	s.c.SetWriteDeadline(time.Now().Add(silence))
	if putFrame(s.out, typ, payload) != nil {
		return s.fail("the keeping half takes nothing")
	}
	return s.flush()
}

// flush sends what was gathered; from now its answers are waited for.
func (s *doorStore) flush() error {
	s.c.SetWriteDeadline(time.Now().Add(silence))
	if s.out.Flush() != nil {
		return s.fail("the keeping half takes nothing")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentAt = time.Now()
	return nil
}

// expectBy says how long the next frame may take: silence once the request is
// sent, and never beyond doorAnswerAtMost after that.
func (s *doorStore) expectBy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	until := now.Add(doorAnswerAtMost) // still sending
	if !s.sentAt.IsZero() {
		until = now.Add(silence)
		if last := s.sentAt.Add(doorAnswerAtMost); last.Before(until) {
			until = last
		}
	}
	s.c.SetReadDeadline(until)
}

// answer is the next frame that is one: signs of life go to alive.
func (s *doorStore) answer(alive func()) (byte, []byte, error) {
	if err := s.failed(); err != nil {
		return 0, nil, err
	}
	for {
		s.expectBy()
		typ, p, err := readFrame(s.in)
		switch {
		case err != nil:
			return 0, nil, s.fail("no answer from the keeping half")
		case typ != doorStill:
			return typ, p, nil
		case len(p) != 0:
			return 0, nil, s.wrong()
		}
		alive()
	}
}

func (s *doorStore) wrong() error { return s.fail("the keeping half answers wrongly") }

// expect reads an empty answer of type want.
func (s *doorStore) expect(want byte, alive func()) error {
	typ, p, err := s.answer(alive)
	if err == nil && (typ != want || len(p) != 0) {
		err = s.wrong()
	}
	return err
}

// sendSums sends sums in frames of type typ, none when there are none.
func (s *doorStore) sendSums(typ byte, sums []Sum) error {
	var b bytes.Buffer
	for _, sum := range sums {
		b.Write(sum[:])
	}
	for piece := range slices.Chunk(b.Bytes(), 32*maxSums) {
		if err := s.send(typ, piece); err != nil {
			return err
		}
	}
	return s.failed()
}

// settle takes all answers that are still to come: ErrFull when there was no room
// for one of the files.
func (s *doorStore) settle(alive func()) error {
	if err := s.failed(); err != nil {
		return err
	}
	var told error
	if s.written > 0 {
		if err := s.flush(); err != nil {
			return err
		}
	}
	for ; s.written > 0; s.written-- {
		typ, p, err := s.answer(alive)
		switch {
		case err != nil:
			return err
		case typ == doorFull && len(p) == 0:
			told = ErrFull
		case typ != doorKept || len(p) != 0: // also doorWrong: they were compared here
			return s.wrong()
		}
	}
	for len(s.asked) > 0 {
		if err := s.take(alive, io.Discard); err != nil && err != ErrGone {
			return err
		}
	}
	return told
}

// settled is settle before what isn't a "W": that there was no room is told at
// the end, by Finish.
func (s *doorStore) settled(alive func()) error {
	if err := s.settle(alive); err != ErrFull {
		return err
	}
	return nil
}

func (s *doorStore) Have(sums []Sum) ([]bool, error) {
	if err := s.settled(nobody); err != nil {
		return nil, err
	}
	have := make([]bool, 0, len(sums))
	for asked := range slices.Chunk(sums, maxSums) {
		if err := s.sendSums(doorHave, asked); err != nil {
			return nil, err
		}
		typ, p, err := s.answer(nobody)
		if err != nil {
			return nil, err
		}
		if typ != doorHaveAnswer || len(p) != len(asked) {
			return nil, s.wrong()
		}
		for _, b := range p {
			if b > 1 {
				return nil, s.wrong()
			}
			have = append(have, b == 1)
		}
	}
	return have, s.failed()
}

// foretell tells a store what is read next: the files at these positions of the
// list, in this order. Only the door has a use for it. What is read then may
// still be something else.
func foretell(s Store, l List, at []int) {
	if d, ok := s.(*doorStore); ok {
		d.list, d.next = l, at
	}
}

func (s *doorStore) Read(sum Sum, alive func(), w io.Writer) error {
	if s.written > 0 {
		if err := s.settled(alive); err != nil {
			return err
		}
	}
	for len(s.asked) > 0 && s.asked[0] != sum { // foretold, but not wanted
		if err := s.take(alive, io.Discard); err != nil && err != ErrGone {
			return err
		}
	}
	if len(s.asked) == 0 {
		if err := s.ask(sum); err != nil {
			return err
		}
	}
	return s.take(alive, w)
}

// ask asks for these contents, and for those that come next when all are small.
func (s *doorStore) ask(sum Sum) error {
	if err := s.failed(); err != nil {
		return err
	}
	s.asked = append(s.asked[:0], sum)
	putFrame(s.out, doorRead, sum[:]) // an error stays in out
	at := slices.IndexFunc(s.next, func(i int) bool { return s.list[i].Sum == sum })
	if at >= 0 {
		size := s.list[s.next[at]].Size
		for s.next = s.next[at+1:]; len(s.next) > 0 && len(s.asked) < readMost; s.next = s.next[1:] {
			e := &s.list[s.next[0]]
			if size += e.Size; size > readBytes {
				break
			}
			s.asked = append(s.asked, e.Sum)
			putFrame(s.out, doorRead, e.Sum[:])
		}
	}
	return s.flush()
}

// take is the answer to the first of asked.
func (s *doorStore) take(alive func(), w io.Writer) error {
	var failed error // of w: the rest is read all the same
	for first := true; ; first = false {
		typ, p, err := s.answer(alive)
		switch {
		case err != nil:
			return err
		case typ == doorContent && len(p) > 0:
			if failed == nil {
				_, failed = w.Write(p)
			}
		case typ == doorContentEnd && len(p) == 0:
			s.asked = s.asked[1:]
			return failed
		case typ == doorGone && len(p) == 0 && first:
			s.asked = s.asked[1:]
			return ErrGone
		default:
			return s.wrong()
		}
	}
}

// Write sends all of r while it reads what comes back: signs of life come
// while room is made, and then the keeping half takes nothing for a while. When
// r fails, the keeping half gets too little and keeps nothing, and the door
// stays usable. A small file goes out with others: that there was no room for one
// of them is told at the first file after the group, or by Finish.
func (s *doorStore) Write(sum Sum, size int64, alive func(), r io.Reader) error {
	if size <= sentWhole {
		return s.writeSmall(sum, size, alive, r)
	}
	if err := s.settle(alive); err != nil {
		return err
	}
	head := binary.BigEndian.AppendUint64(slices.Clone(sum[:]), uint64(size))
	s.mu.Lock()
	s.sentAt = time.Time{}
	s.mu.Unlock()
	s.c.SetWriteDeadline(time.Time{})
	putFrame(s.out, doorWrite, head) // it goes out with the contents
	sent := make(chan error, 1)
	go func() {
		err := s.sendContents(size, r)
		s.expectBy() // a read under way waits for the answer from now
		sent <- err
	}()
	typ, p, err := s.answer(alive)
	var told error
	if err == nil {
		switch {
		case len(p) != 0:
			err = s.wrong()
		case typ == doorFull:
			told = ErrFull
		case typ == doorWrong:
			told = ErrWrong
		case typ != doorKept:
			err = s.wrong()
		}
	}
	failed := <-sent // r is the caller's again
	switch {
	case err != nil:
		return err
	case failed != nil:
		return failed
	}
	return told
}

// writeSmall compares the file with its checksum before any of it is sent, so
// that only ErrFull can be told later.
func (s *doorStore) writeSmall(sum Sum, size int64, alive func(), r io.Reader) error {
	if err := s.failed(); err != nil {
		return err
	}
	b, err := s.fill(io.LimitReader(r, size+1))
	switch {
	case err != io.EOF && err != nil:
		return err
	case int64(len(b)) != size || sha256.Sum256(b) != sum:
		return ErrWrong
	}
	if len(s.asked) > 0 || s.written == groupMost || s.out.Available() < len(b)+framesRoom {
		if err := s.settle(alive); err != nil {
			return err
		}
	}
	// it has its room in out, so nothing goes out here
	putFrame(s.out, doorWrite, binary.BigEndian.AppendUint64(slices.Clone(sum[:]), uint64(size)))
	if size > 0 {
		putFrame(s.out, doorContent, b)
	}
	putFrame(s.out, doorContentEnd, nil)
	s.written++
	return nil
}

// fill reads r into piece until that is full or r is at its end or fails.
func (s *doorStore) fill(r io.Reader) (b []byte, err error) {
	if s.piece == nil {
		s.piece = make([]byte, 256<<10)
	}
	n := 0
	for n < len(s.piece) && err == nil {
		var more int
		more, err = r.Read(s.piece[n:])
		n += more
	}
	return s.piece[:n], err
}

// sendContents sends r as the contents of a "W". Its error is r's; one of the
// door stays in s.
func (s *doorStore) sendContents(size int64, r io.Reader) error {
	// one byte more than size tells the store that there is too much
	r = io.LimitReader(r, size+1)
	var failed error
	for failed == nil {
		b, err := s.fill(r)
		if len(b) > 0 {
			// no deadline: the reading side bounds the wait, and closes
			if s.failed() != nil || putFrame(s.out, doorContent, b) != nil {
				s.fail("the keeping half takes nothing")
				return nil
			}
			s.expectBy()
		}
		failed = err
	}
	s.c.SetWriteDeadline(time.Now().Add(silence))
	if putFrame(s.out, doorContentEnd, nil) != nil || s.out.Flush() != nil {
		s.fail("the keeping half takes nothing")
	}
	s.mu.Lock()
	s.sentAt = time.Now()
	s.mu.Unlock()
	if failed == io.EOF {
		return nil
	}
	return failed
}

func (s *doorStore) Drop(keep []Sum, anew bool, alive func()) error {
	if err := s.settled(alive); err != nil {
		return err
	}
	if err := s.sendSums(doorName, keep); err != nil {
		return err
	}
	var how []byte
	if !anew {
		how = []byte{dropKeeps}
	}
	if err := s.send(doorDrop, how); err != nil {
		return err
	}
	return s.expect(doorDropped, alive)
}

func (s *doorStore) Finish(alive func()) (Use, error) {
	if err := s.settled(alive); err != nil {
		return Use{}, err
	}
	if err := s.send(doorFinish, nil); err != nil {
		return Use{}, err
	}
	typ, p, err := s.answer(alive)
	if err != nil {
		return Use{}, err
	}
	var use Use
	if typ != doorUse || json.Unmarshal(p, &use) != nil || use.Used < 0 || use.Agents < 0 ||
		!slices.Contains([]string{"", "too-large", "no-room", "disk-full", "failed"}, use.Why) {
		return Use{}, s.wrong()
	}
	s.fail("the door is closed") // nothing is called after Finish
	return use, nil
}
