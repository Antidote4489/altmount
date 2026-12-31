// Package compressed unpacks single compressed archive members (RAR, deflate)
// from their packed bytes. They can only be decoded from the start, so the size
// is limited.
package compressed

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/javi11/rardecode/v2"

	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

// MaxFileSize is the largest file (packed or unpacked) that can be unpacked. The
// configured import limits are at most this; they do not apply here, so that lowering
// them keeps imported files readable.
const MaxFileSize = 64 << 30

// maxWindow limits the decoder's memory. A file can ask for up to 4 GB; RAR uses
// 32 MB unless told otherwise.
var maxWindow = rardecode.MaxDictionarySize(128 << 20)

// RarHeaderWindow is how many bytes before a member's data RarHeader needs to
// see. RAR file headers are far smaller unless a name is absurdly long.
const RarHeaderWindow = 16 << 10

var (
	// ErrNoRarHeader means the bytes do not end with a RAR file header.
	ErrNoRarHeader = errors.New("no readable RAR file header before the data")
	// ErrIncomplete means the file continues in a volume that is not there.
	ErrIncomplete = errors.New("compressed file misses its last part")
	// ErrUnsupported marks members that cannot be decoded on their own.
	ErrUnsupported = errors.New("compressed file cannot be unpacked on its own")
)

var (
	rar4Start = rar4Block(append([]byte("Rar!\x1a\x07\x00"), 0, 0, 0x73, 0, 0, 13, 0, 0, 0, 0, 0, 0, 0), 7)
	rar5Start = append([]byte("Rar!\x1a\x07\x01\x00"), rar5Block([]byte{1, 0, 0})...)
)

// RarHeader builds the start of a single-volume archive holding just one member,
// so that header + packed bytes can be decoded like a normal RAR file. before
// holds the bytes in front of the data of the member's last part: only that
// header carries the checksum of the whole file.
func RarHeader(before []byte, packedSize, size int64) ([]byte, error) {
	for i := len(before) - 7; i >= 0; i-- {
		h, _, splitAfter := rar4FileHeader(before[i:], packedSize)
		if h == nil {
			h, _, splitAfter = rar5FileHeader(before[i:], packedSize)
		}
		if h == nil {
			continue
		}
		if splitAfter {
			return nil, ErrIncomplete
		}
		fh, err := parseHeader(h)
		if err != nil {
			return nil, err
		}
		if fh.Solid || fh.Encrypted || fh.UnPackedSize != size {
			return nil, ErrUnsupported
		}
		return h, nil
	}
	return nil, ErrNoRarHeader
}

// parseMu keeps the decoder memory that rardecode allocates just for looking at a
// header from adding up when many volumes are analyzed at once.
var parseMu sync.Mutex

func parseHeader(h []byte) (*rardecode.FileHeader, error) {
	parseMu.Lock()
	defer parseMu.Unlock()
	r, err := rardecode.NewReader(bytes.NewReader(h), maxWindow)
	if err != nil {
		return nil, err
	}
	return r.Next()
}

// rar4Block fills in the checksum of the RAR4 block starting at b[off].
func rar4Block(b []byte, off int) []byte {
	binary.LittleEndian.PutUint16(b[off:], uint16(crc32.ChecksumIEEE(b[off+2:])))
	return b
}

// rar4FileHeader rewrites h as an unsplit file header and reports whether the file
// was split, or returns nil if h is not exactly one RAR4 file header.
func rar4FileHeader(h []byte, packedSize int64) (header []byte, splitBefore, splitAfter bool) {
	const before, after, largeFlag = 0x1, 0x2, 0x100
	if len(h) < 32 || h[2] != 0x74 || int(binary.LittleEndian.Uint16(h[5:])) != len(h) ||
		binary.LittleEndian.Uint16(h) != uint16(crc32.ChecksumIEEE(h[2:])) {
		return nil, false, false
	}
	h = slices.Clone(h)
	flags := binary.LittleEndian.Uint16(h[3:])
	binary.LittleEndian.PutUint16(h[3:], flags&^(before|after))
	binary.LittleEndian.PutUint32(h[7:], uint32(packedSize))
	if flags&largeFlag != 0 {
		if len(h) < 40 {
			return nil, false, false
		}
		binary.LittleEndian.PutUint32(h[32:], uint32(packedSize>>32))
	} else if packedSize > math.MaxUint32 {
		return nil, false, false
	}
	return append(slices.Clone(rar4Start), rar4Block(h, 0)...), flags&before != 0, flags&after != 0
}

// rar5Block prepends size and checksum to a RAR5 block body.
func rar5Block(body []byte) []byte {
	b := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(b)), b...)
}

// rar5FileHeader is rar4FileHeader for RAR5.
func rar5FileHeader(h []byte, packedSize int64) (header []byte, splitBefore, splitAfter bool) {
	const hasExtra, hasData, before, after = 0x1, 0x2, 0x8, 0x10
	if len(h) < 7 {
		return nil, false, false
	}
	b := h[4:]
	next := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			b = nil
			return 0
		}
		b = b[n:]
		return v
	}
	if size := next(); size == 0 || size != uint64(len(b)) || binary.LittleEndian.Uint32(h) != crc32.ChecksumIEEE(h[4:]) {
		return nil, false, false
	}
	if next() != 2 {
		return nil, false, false
	}
	flags := next()
	body := binary.AppendUvarint([]byte{2}, flags&^(before|after))
	if flags&hasExtra != 0 {
		body = binary.AppendUvarint(body, next())
	}
	if flags&hasData == 0 {
		return nil, false, false
	}
	next() // packed size of this part
	body = binary.AppendUvarint(body, uint64(packedSize))
	return append(slices.Clone(rar5Start), rar5Block(append(body, b...))...), flags&before != 0, flags&after != 0
}

// ContinuedFile returns the name of the file that a volume, given its first bytes,
// continues from the volume before it. It returns "" if there is none.
func ContinuedFile(volume []byte) (string, error) {
	var h []byte
	var split bool
	switch {
	case bytes.HasPrefix(volume, rar4Start[:7]):
		const mainBlock, fileBlock, endBlock = 0x73, 0x74, 0x7b
		const encrypted, hasData = 0x80, 0x8000
		for b := volume[7:]; h == nil; {
			if len(b) >= 7 && b[2] == endBlock {
				return "", nil
			}
			if len(b) < 11 {
				return "", ErrNoRarHeader
			}
			flags, size := binary.LittleEndian.Uint16(b[3:]), int64(binary.LittleEndian.Uint16(b[5:]))
			if b[2] == mainBlock && flags&encrypted != 0 {
				return "", ErrNoRarHeader
			}
			if b[2] == fileBlock && size <= int64(len(b)) {
				if h, split, _ = rar4FileHeader(b[:size], 1); h != nil {
					break
				}
			}
			if flags&hasData != 0 {
				size += int64(binary.LittleEndian.Uint32(b[7:]))
			}
			if b[2] == fileBlock || size < 7 || size > int64(len(b)) {
				return "", ErrNoRarHeader
			}
			b = b[size:]
		}
	case bytes.HasPrefix(volume, rar5Start[:8]):
		const fileBlock, encryption, endBlock = 2, 4, 5
		const hasExtra, hasData = 0x1, 0x2
		for b := volume[8:]; h == nil; {
			if len(b) < 7 {
				return "", ErrNoRarHeader
			}
			size, n := binary.Uvarint(b[4:])
			if n <= 0 || size == 0 || size > uint64(len(b)-4-n) {
				return "", ErrNoRarHeader
			}
			end := 4 + n + int(size)
			fields := b[4+n : end]
			next := func() uint64 {
				v, n := binary.Uvarint(fields)
				fields = fields[max(n, 0):]
				return v
			}
			kind, flags := next(), next()
			switch kind {
			case endBlock:
				return "", nil
			case encryption:
				return "", ErrNoRarHeader
			case fileBlock:
				if flags&hasData == 0 { // a folder
					return "", nil
				}
				if h, split, _ = rar5FileHeader(b[:end], 1); h == nil {
					return "", ErrNoRarHeader
				}
				continue
			}
			if flags&hasExtra != 0 {
				next()
			}
			if flags&hasData != 0 {
				data := next()
				if data > uint64(len(b)-end) {
					return "", ErrNoRarHeader
				}
				end += int(data)
			}
			b = b[end:]
		}
	default:
		return "", ErrNoRarHeader
	}
	if !split {
		return "", nil
	}
	fh, err := parseHeader(h)
	if err != nil {
		return "", err
	}
	return fh.Name, nil
}

// EmptyVolume builds a volume without files that takes the place of a missing one.
// like holds the first bytes of another volume of the set. numbered means the
// volumes are named .part1.rar or .001 instead of .rar, .r00.
func EmptyVolume(like []byte, first, numbered bool) []byte {
	if bytes.HasPrefix(like, rar5Start[:8]) {
		v := append(slices.Clone(rar5Start[:8]), rar5Block([]byte{1, 0, 1})...) // multi-volume
		return append(v, rar5Block([]byte{5, 0, 1})...)                         // not the last
	}
	v := slices.Clone(rar4Start)
	v[7+3] = 0x01 // multi-volume
	if numbered {
		v[7+3] |= 0x10
	}
	if first {
		v[7+4] = 0x01
	}
	v = rar4Block(v, 7)
	return append(v, rar4Block([]byte{0, 0, 0x7b, 0x01, 0x40, 7, 0}, 0)...) // not the last
}

// Decode unpacks a member of the given unpacked size to w and verifies its
// checksum. What it has written is only valid if it returns no error.
func Decode(c *metapb.Compression, size int64, packed io.Reader, w io.Writer) (err error) {
	if size <= 0 || size > MaxFileSize {
		return ErrUnsupported
	}
	// The input is untrusted; a decoder bug must not take the mount down.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("decoder failed: %v", r)
		}
	}()
	var r io.Reader = flate.NewReader(packed)
	if len(c.RarHeader) > 0 {
		rr, err := rardecode.NewReader(io.MultiReader(bytes.NewReader(c.RarHeader), packed), maxWindow)
		if err != nil {
			return err
		}
		if _, err := rr.Next(); err != nil {
			return err
		}
		r = rr
	}
	sum := crc32.NewIEEE()
	if n, err := io.CopyN(io.MultiWriter(w, sum), r, size); err != nil {
		return fmt.Errorf("unpack: stopped after %d of %d bytes: %w", n, size, err)
	}
	// Reading past the end is what makes rardecode compare the checksum.
	if n, err := io.ReadFull(r, make([]byte, 1)); n != 0 {
		return errors.New("unpacked file is larger than declared")
	} else if err != io.EOF {
		return fmt.Errorf("unpack: %w", err)
	}
	if len(c.RarHeader) == 0 && sum.Sum32() != c.Crc32 {
		return errors.New("unpacked file has a bad checksum")
	}
	return nil
}
