package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"

	"github.com/klauspost/compress/snappy"
)

// A CS2 demo ("PBDEMS2") starts with 8 magic bytes and two uint32 offsets, then a
// list of commands: varint kind, varint tick, varint size, payload. The first
// command is CDemoFileHeader (map, server). The first offset points to
// CDemoFileInfo (playback time), written when the recording was closed.
// Neither one holds a calendar date.

const (
	demoPreamble  = 16
	kindInfo      = 2
	kindHeader    = 1
	flagSnappy    = 64
	maxHeaderSize = 256 << 10
)

var (
	magicCS2  = []byte("PBDEMS2\x00")
	magicCSGO = []byte("HL2DEMO\x00")

	errNotDemo  = errors.New("not a CS2 demo (often an incomplete download or a web page saved as .dem)")
	errCSGO     = errors.New("this is an old CS:GO demo, CS2 can't play it")
	errBadStart = errors.New("the start of this demo is damaged")
)

// Header is what the start of a demo tells us.
type Header struct {
	Map        string
	Server     string
	InfoOffset int64 // 0 when the recording was never closed properly
}

// ReadHeader reads only the first few hundred bytes of an uncompressed demo.
func ReadHeader(r io.Reader) (Header, error) {
	var h Header
	pre := make([]byte, demoPreamble)
	if _, err := io.ReadFull(r, pre); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return h, errNotDemo
		}
		return h, err
	}
	if bytes.Equal(pre[:8], magicCSGO) {
		return h, errCSGO
	}
	if !bytes.Equal(pre[:8], magicCS2) {
		return h, errNotDemo
	}
	h.InfoOffset = int64(binary.LittleEndian.Uint32(pre[8:12]))
	kind, body, err := readCommand(r)
	if err != nil || kind != kindHeader {
		return h, errBadStart
	}
	err = eachField(body, func(num int, wire int, v uint64, b []byte) {
		switch {
		case num == 3 && wire == 2:
			h.Server = strings.TrimSpace(string(b))
		case num == 5 && wire == 2:
			h.Map = strings.TrimSpace(string(b))
		}
	})
	if err != nil {
		return h, errBadStart
	}
	return h, nil
}

// ReadDuration returns the match length in seconds, or 0 when it isn't recorded.
func ReadDuration(r io.ReaderAt, offset, size int64) float64 {
	if offset < demoPreamble || offset >= size {
		return 0
	}
	kind, body, err := readCommand(io.NewSectionReader(r, offset, size-offset))
	if err != nil || kind != kindInfo {
		return 0
	}
	var secs float64
	_ = eachField(body, func(num int, wire int, v uint64, b []byte) {
		if num == 1 && wire == 5 {
			secs = float64(math.Float32frombits(uint32(v)))
		}
	})
	if math.IsNaN(secs) || secs < 0 || secs > 24*3600 {
		return 0
	}
	return secs
}

func readCommand(r io.Reader) (int, []byte, error) {
	kind, err := readVarint(r)
	if err != nil {
		return 0, nil, err
	}
	if _, err = readVarint(r); err != nil { // tick
		return 0, nil, err
	}
	size, err := readVarint(r)
	if err != nil {
		return 0, nil, err
	}
	if size > maxHeaderSize {
		return 0, nil, errBadStart
	}
	body := make([]byte, size)
	if _, err = io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	if kind&flagSnappy != 0 {
		n, err := snappy.DecodedLen(body)
		if err != nil || n > maxHeaderSize {
			return 0, nil, errBadStart
		}
		if body, err = snappy.Decode(nil, body); err != nil {
			return 0, nil, err
		}
	}
	return int(kind &^ flagSnappy), body, nil
}

func readVarint(r io.Reader) (uint64, error) {
	var v uint64
	var b [1]byte
	for shift := uint(0); shift < 64; shift += 7 {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, err
		}
		v |= uint64(b[0]&0x7f) << shift
		if b[0] < 0x80 {
			return v, nil
		}
	}
	return 0, errBadStart
}

// eachField walks the top level of a protobuf message.
func eachField(b []byte, fn func(num, wire int, v uint64, data []byte)) error {
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return errBadStart
		}
		b = b[n:]
		num, wire := int(tag>>3), int(tag&7)
		switch wire {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return errBadStart
			}
			fn(num, wire, v, nil)
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return errBadStart
			}
			fn(num, wire, binary.LittleEndian.Uint64(b), nil)
			b = b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return errBadStart
			}
			fn(num, wire, 0, b[n:n+int(l)])
			b = b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return errBadStart
			}
			fn(num, wire, uint64(binary.LittleEndian.Uint32(b)), nil)
			b = b[4:]
		default:
			return errBadStart
		}
	}
	return nil
}
