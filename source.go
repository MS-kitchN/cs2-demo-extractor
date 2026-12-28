package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

func init() {
	zip.RegisterDecompressor(zstd.ZipMethodWinZip, zstd.ZipDecompressor())
}

// Source is one demo: a plain file, a compressed file, or one entry in a zip.
type Source struct {
	Path  string
	Entry string // name inside a zip, "" otherwise
	Size  int64  // compressed size on disk
	Stamp time.Time
	Full  int64 // unpacked size when the archive states it, else 0
	Mixed bool  // a zip that also holds files that aren't demos
}

// Name is the file name that may contain the FACEIT match ID.
func (s Source) Name() string {
	if s.Entry != "" {
		return path.Base(strings.ReplaceAll(s.Entry, `\`, "/"))
	}
	return filepath.Base(s.Path)
}

// Loose reports a .dem that is already unpacked.
func (s Source) Loose() bool {
	return s.Entry == "" && strings.EqualFold(filepath.Ext(s.Path), ".dem")
}

// Stream is an opened demo. Read gives unpacked bytes.
type Stream struct {
	io.Reader
	raw     *countReader
	total   int64
	closers []func() error
}

// Fraction is how much of the archive has been read, 0 to 1.
func (s *Stream) Fraction() float64 {
	if s.total <= 0 {
		return 0
	}
	return min(1, float64(s.raw.n.Load())/float64(s.total))
}

func (s *Stream) Close() error {
	var first error
	for i := len(s.closers) - 1; i >= 0; i-- {
		if err := s.closers[i](); err != nil && first == nil {
			first = err
		}
	}
	return first
}

type countReader struct {
	r io.Reader
	n atomic.Int64 // the zstd decoder reads from its own goroutine
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// Open starts reading the demo. The format is decided by content, not extension.
func (s Source) Open() (*Stream, error) {
	st := &Stream{}
	if s.Entry == "" {
		f, err := os.Open(s.Path)
		if err != nil {
			return nil, err
		}
		st.closers = append(st.closers, f.Close)
		st.raw, st.total = &countReader{r: f}, s.Size
	} else {
		z, err := zip.OpenReader(s.Path)
		if err != nil {
			return nil, err
		}
		st.closers = append(st.closers, z.Close)
		var zf *zip.File
		for _, f := range z.File {
			if f.Name == s.Entry {
				zf = f
				break
			}
		}
		if zf == nil {
			st.Close()
			return nil, errors.New("this demo is no longer inside the zip")
		}
		if zf.Flags&1 != 0 {
			st.Close()
			return nil, errors.New("this zip is password protected")
		}
		rc, err := zf.Open()
		if err != nil {
			st.Close()
			return nil, err
		}
		st.closers = append(st.closers, rc.Close)
		st.raw, st.total = &countReader{r: rc}, int64(zf.UncompressedSize64)
	}
	br := bufio.NewReaderSize(st.raw, 1<<20)
	head, _ := br.Peek(4)
	switch {
	case isZstd(head):
		d, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(2), zstd.WithDecoderMaxWindow(1<<31))
		if err != nil {
			st.Close()
			return nil, err
		}
		st.closers = append(st.closers, func() error { d.Close(); return nil })
		st.Reader = d
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		g, err := gzip.NewReader(br)
		if err != nil {
			st.Close()
			return nil, err
		}
		st.closers = append(st.closers, g.Close)
		st.Reader = g
	case bytes.HasPrefix(head, []byte("BZh")):
		st.Reader = bzip2.NewReader(br)
	default:
		st.Reader = br
	}
	return st, nil
}

func isZstd(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	m := binary.LittleEndian.Uint32(b)
	return m == 0xFD2FB528 || m&0xFFFFFFF0 == 0x184D2A50
}

// Peek opens the demo just far enough to read its header.
func (s Source) Peek() (Header, error) {
	st, err := s.Open()
	if err != nil {
		return Header{}, err
	}
	defer st.Close()
	return ReadHeader(st)
}

// Found is one scan hit: a source, or a file that can't be handled.
type Found struct {
	Source
	Err error
}

// looksLikeDemo says whether the name alone promises a demo, so that a failure
// is worth reporting instead of silently ignoring an unrelated archive.
func looksLikeDemo(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".dem") || strings.Contains(n, ".dem.") || faceitRe.MatchString(n)
}

// Inspect lists the demos held in one file. Unrelated files give nothing.
func Inspect(p string, fi os.FileInfo) []Found {
	base := filepath.Base(p)
	src := Source{Path: p, Size: fi.Size(), Stamp: fi.ModTime()}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".dem":
		src.Full = src.Size
		return []Found{{Source: src}}
	case ".zst", ".gz", ".bz2":
		if _, err := src.Peek(); err != nil && !looksLikeDemo(base) {
			return nil
		}
		src.Full = statedSize(p, src.Size)
		return []Found{{Source: src}}
	case ".zip":
		z, err := zip.OpenReader(p)
		if err != nil {
			if looksLikeDemo(base) {
				return []Found{{Source: src, Err: fmt.Errorf("can't open this zip: %w", err)}}
			}
			return nil
		}
		defer z.Close()
		var out []Found
		mixed := false
		for _, f := range z.File {
			n := strings.ToLower(f.Name)
			if f.FileInfo().IsDir() || strings.HasPrefix(n, "__macosx/") {
				continue
			}
			if strings.HasSuffix(n, ".dem") || strings.HasSuffix(n, ".dem.zst") || strings.HasSuffix(n, ".dem.gz") || strings.HasSuffix(n, ".dem.bz2") {
				s := Source{Path: p, Entry: f.Name, Size: int64(f.CompressedSize64), Stamp: fi.ModTime()}
				if strings.HasSuffix(n, ".dem") {
					s.Full = int64(f.UncompressedSize64)
				}
				out = append(out, Found{Source: s})
			} else {
				mixed = true
			}
		}
		for i := range out {
			out[i].Mixed = mixed
		}
		return out
	case ".rar", ".7z":
		if looksLikeDemo(base) {
			return []Found{{Source: src, Err: errors.New("rar and 7z aren't supported, unpack this one by hand")}}
		}
	}
	return nil
}

// statedSize reads the unpacked size some archives carry, without unpacking.
func statedSize(p string, size int64) int64 {
	f, err := os.Open(p)
	if err != nil {
		return 0
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if isZstd(head) {
		var h zstd.Header
		if h.Decode(head) == nil && h.HasFCS && h.FrameContentSize < 1<<40 {
			return int64(h.FrameContentSize)
		}
		return 0
	}
	if n > 2 && head[0] == 0x1f && head[1] == 0x8b && size > 18 {
		var t [4]byte
		if _, err := f.ReadAt(t[:], size-4); err == nil {
			if v := int64(binary.LittleEndian.Uint32(t[:])); v > size/2 {
				return v
			}
		}
	}
	return 0
}
