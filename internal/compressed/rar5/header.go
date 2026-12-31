package rar5

import (
	"bytes"
	"encoding/binary"
)

// maxDictionary limits the memory. RAR uses 32 MB unless told otherwise.
const maxDictionary = 128 << 20

// archiveStart is the signature and the main header of an archive that is not solid.
var archiveStart = []byte("Rar!\x1a\x07\x01\x00\xc5\x1a\x33\x32\x03\x01\x00\x00")

// ParseHeader describes the file of the given unpacked size that has the archive start
// header, as made by compressed.RarHeader. ok is false if it is not RAR 5, or cannot be
// decoded by this package.
func ParseHeader(header []byte, size int64) (f File, ok bool) {
	b, isRar5 := bytes.CutPrefix(header, archiveStart)
	if !isRar5 || size <= 0 || len(b) < 4 {
		return f, false
	}
	b = b[4:] // checksum
	next := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			b, ok = nil, false
			return 0
		}
		b = b[n:]
		return v
	}
	fixed := func() uint32 {
		if len(b) < 4 {
			b, ok = nil, false
			return 0
		}
		v := binary.LittleEndian.Uint32(b)
		b = b[4:]
		return v
	}
	ok = true
	next()                      // size
	next()                      // type
	hasExtra := next()&0x1 != 0 // compressed.RarHeader accepts only files with data
	extra := uint64(0)
	if hasExtra {
		extra = next()
	}
	next() // packed size
	const isFolder, hasTime, hasCRC, unknownSize = 0x1, 0x2, 0x4, 0x8
	flags := next()
	unpackedSize := next()
	next() // attributes
	if flags&hasTime != 0 {
		fixed()
	}
	if flags&hasCRC != 0 {
		f.CRC = fixed()
	}
	info := next()
	next() // operating system
	if name := next(); !ok || name+extra != uint64(len(b)) {
		return f, false
	}
	b = b[uint64(len(b))-extra:]
	for len(b) > 0 {
		n := next()
		if !ok || n > uint64(len(b)) {
			return f, false
		}
		record := b[:n]
		b = b[n:]
		if kind, _ := binary.Uvarint(record); kind == 1 { // encrypted
			return f, false
		}
	}
	const solid = 0x40
	version, method, dictionary := info&0x3f, info>>7&7, int64(0x20000)<<(info>>10&0xf)
	if flags&(isFolder|hasCRC|unknownSize) != hasCRC || unpackedSize != uint64(size) ||
		version != 0 || info&solid != 0 || method == 0 || method > 5 || dictionary > maxDictionary {
		return f, false
	}
	f.Size, f.Dictionary = size, dictionary
	return f, true
}
