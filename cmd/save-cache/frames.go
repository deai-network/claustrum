package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Standard input and the door are rows of frames: one byte of type, four bytes
// of length (big endian, at most maxFrame), the payload.
const maxFrame = 1 << 20

// maxTokenFrame limits the first frame at the door, before the token is
// checked.
const maxTokenFrame = 4 << 10

// From the engine.
const (
	frameHead     byte = 'H' // the head, JSON
	frameList     byte = 'L' // a piece of a list
	frameListEnd  byte = 'l' // the list's end, empty
	frameGiven    byte = 'G' // a piece of the gzip tar asked for; empty: a sign of life
	frameGivenEnd byte = 'g' // its end, empty
)

// At the door: from the folder's half, and the answers.
const (
	doorToken      byte = 'T' // the token, before anything else
	doorHave       byte = 'Q' // checksums
	doorHaveAnswer byte = 'q' // one byte each, 1 there, 0 not
	doorRead       byte = 'R' // a checksum
	doorContent    byte = 'C' // a piece of contents, both ways
	doorContentEnd byte = 'c' // their end
	doorGone       byte = 'x' // gone or damaged
	doorWrite      byte = 'W' // checksum, size in 8 bytes
	doorKept       byte = 'k'
	doorFull       byte = 'f' // no room
	doorWrong      byte = 'w' // not what the checksum says
	doorName       byte = 'N' // checksums to keep
	doorDrop       byte = 'D' // what wasn't named goes; dropKeeps: begin anew later
	doorDropped    byte = 'd'
	doorFinish     byte = 'F'
	doorUse        byte = 'e' // a Use, JSON
	doorStill      byte = 's' // empty, "still at work", before any answer
)

// dropKeeps is the one byte that a doorDrop may have: what stays can't all be
// read again.
const dropKeeps = 1

// silence is how long the program waits for a byte of the engine.
var silence = 60 * time.Second

// readFrame reads one frame: io.EOF when the input ends between two frames.
func readFrame(r io.Reader) (byte, []byte, error) { return readFrameMax(r, maxFrame) }

// readFrameMax is readFrame for a payload of at most limit bytes.
func readFrameMax(r io.Reader, limit int) (byte, []byte, error) {
	var h [5]byte
	if n, err := io.ReadFull(r, h[:]); err != nil {
		if n == 0 && err == io.EOF {
			return 0, nil, io.EOF
		}
		return 0, nil, cutOff(err)
	}
	size := binary.BigEndian.Uint32(h[1:])
	if size > uint32(limit) {
		return 0, nil, badInput("a frame is too long")
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, cutOff(err)
	}
	return h[0], payload, nil
}

func cutOff(err error) error {
	var f *failure
	switch {
	case errors.As(err, &f):
		return f
	case err == io.EOF || err == io.ErrUnexpectedEOF:
		return badInput("the input ends inside a frame")
	}
	return ioFailed("cannot read the input", err)
}

func badInput(text string) *failure { return gaveUp("bad-input", text) }

// writeFrame writes one frame, in one Write.
func writeFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > maxFrame {
		return errors.New("a frame is too long")
	}
	b := append(make([]byte, 0, 5+len(payload)), typ)
	b = binary.BigEndian.AppendUint32(b, uint32(len(payload)))
	_, err := w.Write(append(b, payload...))
	return err
}

// putFrame puts one frame into out; it goes on its way when out is full or
// flushed.
func putFrame(out *bufio.Writer, typ byte, payload []byte) error {
	if len(payload) > maxFrame {
		return errors.New("a frame is too long")
	}
	head := binary.BigEndian.AppendUint32(append(make([]byte, 0, 5), typ), uint32(len(payload)))
	out.Write(head) // its error stays in out
	_, err := out.Write(payload)
	return err
}

// patient reads from the engine and gives up when no byte comes for silence.
// Only the time a Read waits is counted.
type patient struct {
	r       io.Reader
	got     chan chunk
	waiting bool // a read of r is under way
	buf     []byte
	err     error
}

type chunk struct {
	data []byte
	err  error
}

func (p *patient) Read(b []byte) (int, error) { return p.read(b, silence) }

// read waits no longer than wait; 0: for ever.
func (p *patient) read(b []byte, wait time.Duration) (int, error) {
	for len(p.buf) == 0 {
		if p.err != nil {
			return 0, p.err
		}
		if !p.waiting {
			p.waiting = true
			go func() {
				data := make([]byte, 64<<10)
				n, err := p.r.Read(data)
				p.got <- chunk{data[:n], err}
			}()
		}
		var late <-chan time.Time
		if wait > 0 {
			late = time.After(wait)
		}
		select {
		case c := <-p.got:
			p.waiting, p.buf, p.err = false, c.data, c.err
		case <-late:
			return 0, gaveUp("broken-off", "nothing came from the engine")
		}
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

// Part is one part of a save for "fill": At is its folder below --folder ("."
// for that folder), nil for a member that sleeps.
type Part struct{ At *string }

// Head is what the engine says first. Limit and Most are -1 for null. Living is
// nil when the engine didn't tell, and empty when no agent lives. SpareOwn is
// true unless the engine says false.
type Head struct {
	Agent                         string
	Key                           []byte
	Limit, Most, Size, Need, Free int64
	For, Token                    string
	SpareOwn                      bool
	Living                        []string
	Parts                         []Part
}

// allowed is the bytes the whole cache may take: the smaller of Limit and Most,
// -1 when neither is set.
func (h Head) allowed() int64 {
	if h.Most >= 0 && (h.Limit < 0 || h.Most < h.Limit) {
		return h.Most
	}
	return h.Limit
}

// Format prints a head without its key and its token, whatever the verb.
func (h Head) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "head{agent %q, limit %d, most %d, size %d, need %d}", h.Agent, h.Limit, h.Most, h.Size, h.Need)
}

const (
	defaultFree = 2 << 30 // what stays free on the disk when the head doesn't say
	maxLiving   = 4000    // more: as if not told
)

// parseHead judges the head of a command; door: "lay" or "fill" with --door.
// "keep" is told the token that its door asks for.
// No text quotes what was sent: the key is in it.
func parseHead(payload []byte, cmd string, door bool) (Head, error) {
	var raw struct {
		V        int             `json:"v"`
		Agent    string          `json:"agent"`
		Key      json.RawMessage `json:"key"`
		Limit    *int64          `json:"limit"`
		Most     *int64          `json:"most"`
		Size     *int64          `json:"size"`
		Free     *int64          `json:"free"`
		Need     *int64          `json:"need"`
		For      string          `json:"for"`
		Token    string          `json:"token"`
		SpareOwn *bool           `json:"spare_own"`
		Living   []string        `json:"living"`
		Parts    []struct {
			At *string `json:"at"`
		} `json:"parts"`
	}
	bad := func(what string) (Head, error) { return Head{}, badInput("the head: " + what) }
	if err := json.Unmarshal(payload, &raw); err != nil {
		return bad("not the JSON it has to be")
	}
	if raw.V != 1 {
		return bad("v is not 1")
	}
	h := Head{Limit: -1, Most: -1, Free: defaultFree, For: raw.For,
		SpareOwn: raw.SpareOwn == nil || *raw.SpareOwn}
	for _, n := range []struct {
		from *int64
		to   *int64
	}{{raw.Limit, &h.Limit}, {raw.Most, &h.Most}, {raw.Size, &h.Size}, {raw.Free, &h.Free}, {raw.Need, &h.Need}} {
		if n.from != nil {
			if *n.from < 0 {
				return bad("a number is below 0")
			}
			*n.to = *n.from
		}
	}
	// JSON gives U+FFFD for what isn't UTF-8, and that names something else.
	if strings.ContainsRune(raw.For, utf8.RuneError) {
		return bad("for is not UTF-8")
	}
	if cmd == "fill" {
		if raw.Parts == nil {
			return bad("no parts")
		}
		for _, p := range raw.Parts {
			part := Part{}
			if p.At != nil {
				at, ok := below(*p.At)
				if !ok || strings.ContainsRune(at, utf8.RuneError) {
					return bad("a part is not a UTF-8 path below the folder")
				}
				part.At = &at
			}
			h.Parts = append(h.Parts, part)
		}
	}
	if door {
		if raw.Token == "" || raw.Key != nil {
			return bad("through the door it has a token and no key")
		}
		h.Token = raw.Token
		return h, nil
	}
	h.Agent = raw.Agent
	if cmd == "keep" {
		if raw.Token == "" {
			return bad("no token for the door")
		}
		h.Token = raw.Token
	}
	if raw.Living != nil && len(raw.Living) <= maxLiving {
		for _, a := range raw.Living {
			if !isHex32(a) {
				return bad("living names something that is no agent")
			}
		}
		h.Living = raw.Living
	}
	if cmd == "trim" {
		if raw.Key != nil {
			return bad("a trim has no key")
		}
		if h.Agent != "" && !isHex32(h.Agent) {
			return bad("agent")
		}
		return h, nil
	}
	if !isHex32(h.Agent) {
		return bad("agent")
	}
	if json.Unmarshal(raw.Key, &h.Key) != nil || len(h.Key) != 32 {
		return bad("key")
	}
	if h.Size < 1 {
		return bad("size")
	}
	return h, nil
}

// below is a part's path cleaned; false when it isn't inside the folder.
func below(at string) (string, bool) {
	if strings.HasPrefix(at, "/") || strings.ContainsRune(at, 0) || slices.Contains(strings.Split(at, "/"), "..") {
		return "", false
	}
	return path.Clean(at), true // "" becomes "."
}

func isHex32(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// engine is what comes on standard input.
type engine struct{ in *patient }

func newEngine(r io.Reader) *engine {
	return &engine{&patient{r: r, got: make(chan chunk, 1)}}
}

// frame is the next frame where one has to come.
func (e *engine) frame() (byte, []byte, error) {
	typ, p, err := readFrame(e.in)
	if err == io.EOF {
		err = badInput("the input ends early")
	}
	return typ, p, err
}

func (e *engine) head(cmd string, door bool) (Head, error) {
	typ, p, err := e.frame()
	if err != nil {
		return Head{}, err
	}
	if typ != frameHead {
		return Head{}, badInput("the input doesn't begin with a head")
	}
	return parseHead(p, cmd, door)
}

// list reads one list, up to its end. alive is called for each frame taken.
func (e *engine) list(alive func()) (List, error) {
	f := &framed{e: e, data: frameList, last: frameListEnd, alive: alive}
	l, err := readList(f)
	if err == nil {
		_, err = io.Copy(io.Discard, f)
	}
	return l, err
}

// given reads what was asked for, a gzip tar, up to its "g": it has to be read
// to its end (io.EOF) before the next is asked for. Signs of life are taken
// here and give no bytes. alive is called for each frame taken, for these too:
// the engine may read for long before it has something to give, and only an
// answer tells it that the program is still there.
func (e *engine) given(alive func()) io.Reader {
	return &framed{e: e, data: frameGiven, last: frameGivenEnd, alive: alive}
}

// untilClosed waits for the end of standard input, however long it takes.
func (e *engine) untilClosed() error {
	b := make([]byte, 4<<10)
	for {
		if _, err := e.in.read(b, 0); err == io.EOF {
			return nil
		} else if err != nil {
			return ioFailed("cannot read the input", err)
		}
	}
}

// framed is the bytes of the frames of type data, up to the frame of type last.
type framed struct {
	e          *engine
	data, last byte
	alive      func()
	buf        []byte
	done       bool
	err        error
}

func (f *framed) Read(b []byte) (int, error) {
	for len(f.buf) == 0 {
		switch {
		case f.err != nil:
			return 0, f.err
		case f.done:
			return 0, io.EOF
		}
		typ, p, err := f.e.frame()
		switch {
		case err != nil:
			f.err = err
		case typ == f.data:
			f.buf = p
			f.alive()
		case typ == f.last && len(p) == 0:
			f.done = true
		default:
			f.err = badInput("a frame that has no place here")
		}
	}
	n := copy(b, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

// layEnd is the "end" line of "lay".
type layEnd struct {
	CacheBytes  int64 `json:"cache_bytes"`  // contents that came from the cache
	ServerBytes int64 `json:"server_bytes"` // contents that the engine gave
	Thrown      int64 `json:"thrown"`       // stored files found damaged and thrown away
	Use
}

// uncountedEnd is a layEnd when the store failed at its end, so that nobody
// counted what the cache takes: "used" and "agents" aren't in it.
type uncountedEnd struct {
	CacheBytes  int64  `json:"cache_bytes"`
	ServerBytes int64  `json:"server_bytes"`
	Thrown      int64  `json:"thrown"`
	Kept        bool   `json:"kept"`
	Why         string `json:"why"`
}

// fillEnd is the "end" line of "fill".
type fillEnd struct {
	ReadBytes int64 `json:"read_bytes"` // contents read from the folder
	Thrown    int64 `json:"thrown"`
	Use
}

// lines is the way back to the engine: JSON lines. After "end" or "failed"
// nothing more is written, whoever asks: over SSH what follows is tar's.
type lines struct {
	mu     sync.Mutex
	w      io.Writer
	last   time.Time
	closed bool
}

// lineEvery is how long "at" keeps quiet after a line.
var lineEvery = 5 * time.Second

func newLines(w io.Writer) *lines { return &lines{w: w} }

// want asks for the entries at these positions of the list, ascending; none:
// nothing more.
func (l *lines) want(at []int) error {
	var ranges []string
	for i := 0; i < len(at); {
		j := i
		for j+1 < len(at) && at[j+1] == at[j]+1 {
			j++
		}
		r := strconv.Itoa(at[i])
		if j > i {
			r += "-" + strconv.Itoa(at[j])
		}
		ranges = append(ranges, r)
		i = j + 1
	}
	return l.write("want", strings.Join(ranges, ","), 0, false)
}

// at is the sign of life. It is called from the work itself, as often as the
// work likes: it writes when the last line is older than lineEvery.
func (l *lines) at(pos int) error { return l.write("at", pos, lineEvery, false) }

// end writes the last line of a command that did its work: a layEnd, a fillEnd
// or a Use.
func (l *lines) end(v any) error { return l.write("end", v, 0, true) }

// ready is "keep"'s line when its door is there.
func (l *lines) ready() error { return l.write("ready", true, 0, false) }

func (l *lines) failed(f *failure) error { return l.write("failed", f, 0, true) }

func (l *lines) write(kind string, v any, quiet time.Duration, last bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || time.Since(l.last) < quiet {
		return nil
	}
	b, err := json.Marshal(map[string]any{kind: v})
	if err != nil {
		return err
	}
	l.last, l.closed = time.Now(), last
	_, err = l.w.Write(append(b, '\n'))
	return err
}
