package main

// Large files are packed with gzip before they go to the bucket (#145): nearly all that a bucket costs is bytes, and
// those of build outputs shrink to about a third. What store.go calls a blob's size and hash are always those of
// the file itself, and a packed object has the same name as a plain one. It differs by a mark in its metadata, which
// each HEAD and GET brings along, so telling them apart costs no call. The mark isn't Content-Encoding, which what
// is between here and the bucket may act on.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"runtime"
	"syscall"
)

const (
	// Files below this are 3% of the bytes and nearly all of the files.
	packFrom = 1 << 20
	// So many files are packed at once, each by one thread and in memory, up to packedMost bytes of the result: a PUT
	// needs the length and the hash before the first byte. What would be larger is sent as it is.
	packers    = 2
	packedMost = 256 << 20
	packChunk  = 1 << 20
	// A file must lose a tenth, or unpacking it isn't worth the time.
	packedShare = 0.9
)

// packMark is the metadata of a packed object. It has both sizes, so an object that was cut short or belongs to
// another file shows in a HEAD.
func packMark(packed, size int64) string { return fmt.Sprintf("gzip-%d-%d", packed, size) }

// holds says whether an object can be the blob, as far as sizes tell.
func (o s3Object) holds(d digest) bool {
	if o.Packed != "" {
		return o.Packed == packMark(o.Size, d.size)
	}
	return o.Size < 0 || o.Size == d.size
}

// --- Packing

var (
	errLarge    = errors.New("a file for packFiles")
	errTooLarge = errors.New("the packed file is too large")
)

// packFiles copies the large files that copyFiles has put aside, new ones first. They wait here for a place and for the
// processor, while the small ones go on.
func (s *store) packFiles() {
	// Only this thread, which is never given back: builds come first.
	runtime.LockOSThread()
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 19)
	for s.breaker.wait(s.ctx) {
		var f file
		select {
		case f = <-s.big:
		default:
			select {
			case f = <-s.big:
			case f = <-s.bigOld:
			case <-s.ctx.Done():
				return
			}
		}
		s.active.Add(1)
		s.copyOnce(f, nil)
		s.active.Add(-1)
	}
}

// packedFile is a packed file in memory. Its parts are never moved or used again, as net/http can still be reading
// them after a PUT has failed.
type packedFile struct {
	parts [][]byte
	size  int64
	most  int64
	sum   [sha256.Size]byte
}

func (p *packedFile) Write(b []byte) (int, error) {
	if p.size+int64(len(b)) > p.most {
		return 0, errTooLarge
	}
	for rest := b; len(rest) > 0; {
		last := len(p.parts) - 1
		if last < 0 || len(p.parts[last]) == packChunk {
			p.parts = append(p.parts, make([]byte, 0, packChunk))
			last++
		}
		n := min(len(rest), packChunk-len(p.parts[last]))
		p.parts[last] = append(p.parts[last], rest[:n]...)
		rest = rest[n:]
	}
	p.size += int64(len(b))
	return len(b), nil
}

func (p *packedFile) reader() io.Reader {
	parts := make([]io.Reader, len(p.parts))
	for i, part := range p.parts {
		parts[i] = bytes.NewReader(part)
	}
	return io.MultiReader(parts...)
}

// pack returns a file packed, or nil if it is to be sent as it is. It reads no faster than files are sent, so it
// takes the disk and the processor from nobody for long. errCorrupt: the file isn't what its name says.
func (s *store) pack(in io.ReaderAt, d digest) (*packedFile, error) {
	if !shrinks(in, d.size) {
		return nil, nil
	}
	packed := &packedFile{most: min(packedMost, int64(float64(d.size)*packedShare))}
	sum := sha256.New()
	out, _ := gzip.NewWriterLevel(io.MultiWriter(packed, sum), gzip.BestSpeed)
	from := newVerified(io.NewSectionReader(in, 0, d.size), d)
	for buffer := make([]byte, 64<<10); ; {
		n, err := from.Read(buffer)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errCorrupt // or cut short, or unreadable: not a file to keep
		}
		s.pace.wait(s.ctx, n)
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		if _, err := out.Write(buffer[:n]); err != nil {
			return nil, nil
		}
	}
	if out.Close() != nil {
		return nil, nil
	}
	sum.Sum(packed.sum[:0])
	return packed, nil
}

// shrinks tries eight pieces of a file, half a megabyte in all, so that one that is packed already costs a few
// milliseconds. Spread out, because the start of a file can be unlike the rest.
func shrinks(in io.ReaderAt, size int64) bool {
	const pieces, piece = 8, 64 << 10
	out := &packedFile{most: pieces * piece * 2}
	w, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	var tried int64
	for i := range int64(pieces) {
		n, _ := io.Copy(w, io.NewSectionReader(in, (size-piece)/(pieces-1)*i, piece))
		tried += n
	}
	return w.Close() == nil && float64(out.size) < float64(tried)*packedShare
}

// --- Unpacking

// unpacked reads a blob from its object, whichever form that has. All that it asks the bucket for goes through
// resumed, which counts the bytes that arrive and can go on in the middle of them: a connection that breaks
// costs no byte twice. A packed blob is read from its start only, and so is every other, for its hash.
type unpacked struct {
	from *resumed
	gzip *gzip.Reader
	left int64 // of the blob
}

func (u *unpacked) Read(p []byte) (int, error) {
	if u.from.total == 0 { // the first answer says which form it is
		if err := u.from.connect(); err != nil {
			return 0, err
		}
	}
	if !u.from.packed {
		return u.from.Read(p)
	}
	if u.gzip == nil {
		var err error
		if u.gzip, err = gzip.NewReader(bufio.NewReaderSize(u.from, 64<<10)); err != nil {
			return 0, u.wrong(err)
		}
	}
	n, err := u.gzip.Read(p[:min(int64(len(p)), u.left)])
	u.left -= int64(n)
	if u.left > 0 {
		if err != nil {
			err = u.wrong(err)
		}
		return n, err
	}
	// It must end here, before its last bytes are given out. No more than one byte too many is ever unpacked.
	var more [1]byte
	if n, err := io.ReadFull(u.gzip, more[:]); n > 0 || err != io.EOF {
		return 0, u.wrong(err)
	}
	return n, nil
}

// wrong tells an object that can't be unpacked, or to another length, from a bucket that stopped sending.
func (u *unpacked) wrong(err error) error {
	if u.from.failed != nil {
		return u.from.failed
	}
	return errCorrupt
}
