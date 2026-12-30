package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"time"
)

// tarOut writes the archive: a GNU tar in a gzip stream that is not packed,
// since tar reads it on the same machine.
type tarOut struct {
	buf *bufio.Writer
	gz  *gzip.Writer
	tar *tar.Writer
	pre string // before each name: "./" in the archive of a whole folder
}

// newTarOut begins an archive on w; whole: the folder itself, ".", is in it.
func newTarOut(w io.Writer, whole bool) *tarOut {
	buf := bufio.NewWriterSize(w, 256<<10)
	gz, _ := gzip.NewWriterLevel(buf, gzip.NoCompression) // fails only for an unknown level
	t := &tarOut{buf: buf, gz: gz, tar: tar.NewWriter(gz)}
	if whole {
		t.pre = "./"
	}
	return t
}

// maxOwner is what the header holds of an owner's name; a longer one is left
// out, and the number counts.
const maxOwner = 31

// header writes e's header: a folder's name with a slash behind, everything as
// the list has it. dev is the header that e came with, for an
// entry of kind 'o'; else nil.
func (t *tarOut) header(e Entry, dev *tar.Header) error {
	h := &tar.Header{Format: tar.FormatGNU, Name: t.pre + e.Path, Mode: int64(e.Mode & 0o7777),
		Uid: int(e.UID), Gid: int(e.GID), Uname: e.User, Gname: e.Group, ModTime: time.Unix(e.Mtime, 0)}
	if len(h.Uname) > maxOwner {
		h.Uname = ""
	}
	if len(h.Gname) > maxOwner {
		h.Gname = ""
	}
	switch e.Kind {
	case 'f':
		h.Typeflag, h.Size = tar.TypeReg, e.Size
	case 'd':
		h.Typeflag = tar.TypeDir
		if h.Name += "/"; e.Path == "." {
			h.Name = "./"
		}
	case 'l':
		h.Typeflag, h.Linkname = tar.TypeSymlink, e.Target
	case 'h':
		h.Typeflag, h.Linkname = tar.TypeLink, t.pre+e.Target
	case 'o':
		h.Typeflag, h.Devmajor, h.Devminor = dev.Typeflag, dev.Devmajor, dev.Devminor
	}
	return t.failed(t.tar.WriteHeader(h))
}

func (t *tarOut) Write(b []byte) (int, error) {
	n, err := t.tar.Write(b)
	return n, t.failed(err)
}

// flush brings all that was written to the reader; the archive's end is still
// missing.
func (t *tarOut) flush() error {
	return t.failed(errors.Join(t.tar.Flush(), t.gz.Flush(), t.buf.Flush()))
}

// close writes the archive's end.
func (t *tarOut) close() error {
	return t.failed(errors.Join(t.tar.Close(), t.gz.Close(), t.buf.Flush()))
}

func (t *tarOut) failed(err error) error {
	if err == nil {
		return nil
	}
	return ioFailed("cannot write the archive", err)
}
