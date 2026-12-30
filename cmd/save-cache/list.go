package main

import (
	"bufio"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// Entry is one entry of a save's list. Kind is 'f' file, 'd' folder, 'l' link,
// 'h' hard link (Target is the first name) or 'o' other. Every 'f' has its Sum.
// Names are bytes, whatever they are.
type Entry struct {
	Kind        byte
	Mode        uint32
	Size, Mtime int64
	UID, GID    int64
	User, Group string
	Path        string
	Target      string
	Sum         Sum
}

// List is a save's list, in archive order; "want" names positions in it.
type List []Entry

// What a list unpacks to isn't limited by the frames: a field and the number of
// entries are, before they are stored.
const maxField = 64 << 10

var maxEntries = 2_000_000

// readList reads the list for the program from its gzip bytes: gzip over
// fields, each ended by NUL: "1"; for each entry kind, mode, size, mtime, uid,
// gid, user, group, path, target, sha256 (numbers decimal, what is missing
// empty); at the end "end" and the number of entries.
func readList(r io.Reader) (List, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, badList(err)
	}
	f := &fields{r: bufio.NewReaderSize(z, maxField+1)} // and its NUL
	if f.next() != "1" {
		return nil, f.failed()
	}
	list := List{}
	for {
		kind := f.next()
		if kind == "end" {
			break
		}
		if len(kind) != 1 || !strings.Contains("fdlho", kind) || len(list) >= maxEntries {
			return nil, f.failed()
		}
		e := Entry{Kind: kind[0]}
		mode := f.number()
		e.Mode = uint32(mode)
		e.Size, e.Mtime, e.UID, e.GID = f.number(), f.number(), f.number(), f.number()
		e.User, e.Group, e.Path, e.Target = f.next(), f.next(), f.next(), f.next()
		sum := f.next()
		if e.Kind == 'f' {
			if n, err := hex.Decode(e.Sum[:], []byte(sum)); len(sum) != 64 || err != nil || n != 32 {
				return nil, f.failed()
			}
		} else if sum != "" {
			return nil, f.failed()
		}
		if f.err != nil || mode < 0 || mode > math.MaxUint32 || e.Size < 0 {
			return nil, f.failed()
		}
		list = append(list, e)
	}
	if f.number() != int64(len(list)) || f.err != nil {
		return nil, f.failed()
	}
	// nothing follows, and gzip's own checksum is right
	if _, err := f.r.ReadByte(); err != io.EOF {
		f.err = err
		return nil, f.failed()
	}
	return list, nil
}

// fields reads the NUL-ended fields; the first error stays.
type fields struct {
	r   *bufio.Reader
	err error
}

func (f *fields) next() string {
	if f.err != nil {
		return ""
	}
	s, err := f.r.ReadSlice(0) // bufio.ErrBufferFull: the field is too long
	if err != nil {
		f.err = err
		return ""
	}
	return string(s[:len(s)-1])
}

func (f *fields) number() int64 {
	n, err := strconv.ParseInt(f.next(), 10, 64)
	if err != nil && f.err == nil {
		f.err = err
	}
	return n
}

func (f *fields) failed() error { return badList(f.err) }

// badList is "bad-input", unless reading the input failed by itself.
func badList(err error) error {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	return badInput("the list is not whole")
}
