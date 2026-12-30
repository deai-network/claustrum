package main

// The index: gzip over JSON lines, sealed. It names no path.
//
//	{"v":1}
//	["f", <sha256>, [[<pack>, <offset>, <length>, <sha256 of the piece>], …]]
//	{"files": <number of "f" lines>}

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"
)

const indexName = "index"

// isWritten: the file is there and all its pieces are in packs that are written.
func (s *packStore) isWritten(sum Sum) bool {
	for _, p := range s.files[sum] {
		at, ok := s.pieces[p]
		if !ok || !s.packs[at.pack] {
			return false
		}
	}
	return true
}

func (s *packStore) encodeIndex() ([]byte, error) {
	var lines []any
	files := 0
	for sum := range s.files {
		if !s.isWritten(sum) {
			continue
		}
		parts := [][]any{}
		for _, p := range s.files[sum] {
			at := s.pieces[p]
			parts = append(parts, []any{at.pack, at.off, at.n, hex.EncodeToString(p[:])})
		}
		lines = append(lines, []any{"f", hex.EncodeToString(sum[:]), parts})
		files++
	}
	var out bytes.Buffer
	z, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(z)
	err = enc.Encode(map[string]int{"v": 1})
	for _, line := range lines {
		err = errors.Join(err, enc.Encode(line))
	}
	err = errors.Join(err, enc.Encode(map[string]int{"files": files}), z.Close())
	return out.Bytes(), err
}

// saveIndex writes the index. While it finds no room, the pack that this session
// wrote last goes; when there is none, the index on the disk stays.
func (s *packStore) saveIndex() error {
	for {
		plain, err := s.encodeIndex()
		if err != nil {
			return ioFailed("cannot make the index", err)
		}
		sealed, err := seal(s.key, s.sealedAs("index", indexName), plain)
		if err != nil {
			return err
		}
		err = s.agent.put(indexName, sealed, s.alive)
		if err == nil {
			s.dirty = false
			return nil
		}
		if !errors.Is(err, ErrFull) {
			return err
		}
		s.refused(err)
		if len(s.session) == 0 {
			return nil
		}
		if err := s.removePack(s.session[len(s.session)-1]); err != nil {
			return err
		}
	}
}

// load takes the index and removes every file of the folder that it doesn't
// name. An index that doesn't open is an empty cache.
func (s *packStore) load() error {
	sealed, err := s.agent.read(indexName)
	switch {
	case err == nil:
		plain, err := open(s.key, s.sealedAs("index", indexName), sealed)
		if err != nil && !errors.Is(err, errDamaged) {
			return err
		}
		if err != nil || !s.decodeIndex(plain) {
			s.forgetAll()
			if err := s.agent.remove(indexName); err != nil {
				return err
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return ioFailed("cannot read the index", err)
	}
	names, err := s.agent.names()
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for _, name := range names {
		there[name] = true
		if !s.packs[name] && name != indexName {
			if err := s.agent.remove(name); err != nil {
				return err
			}
		}
	}
	for name := range s.packs {
		if !there[name] {
			s.forget(name)
		}
	}
	return nil
}

func isPackName(name string) bool {
	hex, ok := strings.CutPrefix(name, "p-")
	return ok && isHex32(hex)
}

func sumOfHex(text string) (sum Sum, ok bool) {
	b, err := hex.DecodeString(text)
	if err != nil || len(b) != len(sum) {
		return sum, false
	}
	return Sum(b), true
}

// decodeIndex fills the store from the lines; false: it is not a whole index.
func (s *packStore) decodeIndex(data []byte) bool {
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return false
	}
	lines := bufio.NewReader(z)
	files, first := 0, true
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return false // it ends before its last line
		}
		var head struct {
			V     int  `json:"v"`
			Files *int `json:"files"`
		}
		if line[0] == '{' {
			if json.Unmarshal(line, &head) != nil {
				return false
			}
			if first {
				first = false
				if head.V != 1 {
					return false
				}
				continue
			}
			_, err := lines.ReadByte()
			return head.Files != nil && *head.Files == files && err == io.EOF
		}
		var kind, name string
		var rest json.RawMessage
		if first || json.Unmarshal(line, &[]any{&kind, &name, &rest}) != nil {
			return false
		}
		sum, ok := sumOfHex(name)
		var parts [][]json.RawMessage
		if kind != "f" || !ok || json.Unmarshal(rest, &parts) != nil {
			return false
		}
		s.files[sum] = []Sum{}
		for _, part := range parts {
			var at loc
			var text string
			if len(part) != 4 || json.Unmarshal(part[0], &at.pack) != nil || json.Unmarshal(part[1], &at.off) != nil ||
				json.Unmarshal(part[2], &at.n) != nil || json.Unmarshal(part[3], &text) != nil {
				return false
			}
			p, ok := sumOfHex(text)
			if !ok || !isPackName(at.pack) || at.off < 0 || at.n < 1 || at.off > packSize-at.n {
				return false
			}
			s.pieces[p], s.packs[at.pack] = at, true
			s.files[sum] = append(s.files[sum], p)
		}
		files++
	}
}
