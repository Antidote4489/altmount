// Package rar5 decodes single files compressed with RAR 5 and can start in their
// middle. A normal decoder has to begin at the start of the file, as any part may
// refer back to data up to one dictionary before it. While a file is decoded once in
// full, Record saves points to restart from, each with the older bytes that are used
// before the next point. Those are few for videos, which hardly repeat themselves.
//
// The decoder is based on github.com/nwaples/rardecode, see LICENSE.
package rar5

import (
	"encoding/binary"
	"errors"
	"io"
)

const (
	mainSize      = 306
	offsetSize    = 64
	lowOffsetSize = 16
	lengthSize    = 44
	tableSize     = mainSize + offsetSize + lowOffsetSize + lengthSize

	// chunkSize is about how much is decoded at a time. With the longest match, it must
	// fit into the smallest window.
	chunkSize     = 64 << 10
	minWindow     = 256 << 10
	maxFilterSize = 4 << 20 // the same limit as in unrar
	maxFilters    = 8192
	maxChain      = 16 // filters on the same data, so that they cannot take forever
)

// ErrCorrupt means that the packed data cannot be decoded.
var ErrCorrupt = errors.New("rar5: corrupt data")

// bitReader reads bits from a block of packed data and ends with io.EOF after it.
type bitReader struct {
	r      io.Reader
	buf    []byte
	i, n   int   // unread part of buf
	offset int64 // packed position of the next byte

	v     uint64 // bits read ahead
	bits  uint8  // how many of them are unread
	limit int    // bits left in the block, without those read ahead
}

func (r *bitReader) unreadBits(n uint8) { r.bits += n }

func (r *bitReader) nextByte() (byte, error) {
	for r.i == r.n {
		n, err := r.r.Read(r.buf)
		r.i, r.n = 0, n
		if n == 0 && err != nil {
			if err == io.EOF {
				err = ErrCorrupt // there must be more
			}
			return 0, err
		}
	}
	b := r.buf[r.i]
	r.i++
	r.offset++
	return b, nil
}

func (r *bitReader) readBits(n uint8) (int, error) {
	for n > r.bits {
		if r.limit == 0 {
			return 0, io.EOF
		}
		c, err := r.nextByte()
		if err != nil {
			return 0, err
		}
		r.v = r.v<<8 | uint64(c)
		r.bits += 8
		r.limit -= 8
		if r.limit < 0 { // the end of the byte does not belong to the block
			extra := uint8(-r.limit)
			r.limit = 0
			r.v >>= extra
			r.bits -= extra
		}
	}
	r.bits -= n
	return int(r.v >> r.bits & (1<<n - 1)), nil
}

type filter struct {
	start  int64
	length int
	kind   int // 0: delta, 1: E8, 2: E8 and E9, 3: ARM
	params int // channels of a delta filter
}

func (f filter) end() int64 { return f.start + int64(f.length) }

// decoder unpacks one file. The window is a ring that holds the byte at position p
// at index p modulo its size, before filters.
type decoder struct {
	br   bitReader
	size int64 // of the unpacked file

	codes     [tableSize]byte
	main      huffmanDecoder
	offsets   huffmanDecoder
	lowOffset huffmanDecoder
	lengths   huffmanDecoder

	inBlock   bool
	lastBlock bool
	offset    [4]int
	length    int

	win []byte
	w   int   // index of pos in win
	pos int64 // position that is decoded next

	filters   []filter
	filterEnd int64  // the window differs from the output up to here
	raw       []byte // decoded, but not returned yet
	rawAt     int64
	used      int // how much of raw the last call of next returned

	atBlock func() error                 // called before each block
	onCopy  func(from int64, length int) // called before each copy from the window
}

func windowSize(dictionary, size int64) int {
	return int(max(min(dictionary, size), minWindow))
}

func newDecoder(packed io.Reader, win []byte, size int64) *decoder {
	return &decoder{br: bitReader{r: packed, buf: make([]byte, 64<<10)}, size: size, win: win}
}

func (d *decoder) initTables() {
	c := d.codes[:]
	d.main.init(c[:mainSize])
	c = c[mainSize:]
	d.offsets.init(c[:offsetSize])
	c = c[offsetSize:]
	d.lowOffset.init(c[:lowOffsetSize])
	d.lengths.init(c[lowOffsetSize:])
}

func (d *decoder) readBlockHeader() error {
	flags, err := d.br.nextByte()
	if err != nil {
		return err
	}
	want, err := d.br.nextByte()
	if err != nil {
		return err
	}
	count := int(flags>>3&3) + 1
	if count == 4 {
		return ErrCorrupt
	}
	sum, size := 0x5a^flags, 0
	for i := range count {
		b, err := d.br.nextByte()
		if err != nil {
			return err
		}
		sum ^= b
		size |= int(b) << (8 * i)
	}
	if sum != want || size == 0 {
		return ErrCorrupt
	}
	d.br.limit = (size-1)*8 + int(flags&7) + 1
	d.br.bits = 0
	d.lastBlock = flags&0x40 != 0
	if flags&0x80 != 0 {
		if err := readCodeLengthTable(&d.br, d.codes[:]); err != nil {
			return err
		}
		d.initTables()
	}
	return nil
}

func (d *decoder) copyMatch(length, offset int) error {
	if offset <= 0 || int64(offset) > d.pos || offset > len(d.win) {
		return ErrCorrupt
	}
	if d.onCopy != nil {
		d.onCopy(d.pos-int64(offset), length)
	}
	d.pos += int64(length)
	from := d.w - offset
	if from < 0 {
		from += len(d.win)
	}
	if offset >= length && from+length <= len(d.win) && d.w+length <= len(d.win) {
		copy(d.win[d.w:d.w+length], d.win[from:])
		if d.w += length; d.w == len(d.win) {
			d.w = 0
		}
		return nil
	}
	for range length {
		d.win[d.w] = d.win[from]
		if d.w++; d.w == len(d.win) {
			d.w = 0
		}
		if from++; from == len(d.win) {
			from = 0
		}
	}
	return nil
}

func (d *decoder) slotToLength(n int) (int, error) {
	if n >= 8 {
		bits := uint8(n/4 - 1)
		b, err := d.br.readBits(bits)
		if err != nil {
			return 0, err
		}
		n = (4|n&3)<<bits | b
	}
	return n + 2, nil
}

func (d *decoder) copyNew(slot int) error {
	length, err := d.slotToLength(slot)
	if err != nil {
		return err
	}
	slot, err = d.offsets.readSym(&d.br)
	if err != nil {
		return err
	}
	offset := 1
	if slot < 4 {
		offset += slot
	} else {
		bits := uint8(slot/2 - 1)
		offset += (2 | slot&1) << bits
		low := 0
		if bits < 4 {
			low, err = d.br.readBits(bits)
		} else {
			if bits > 4 {
				high, err := d.br.readBits(bits - 4)
				if err != nil {
					return err
				}
				offset += high << 4
			}
			low, err = d.lowOffset.readSym(&d.br)
		}
		if err != nil {
			return err
		}
		offset += low
	}
	for _, far := range []int{0x100, 0x2000, 0x40000} {
		if offset > far {
			length++
		}
	}
	copy(d.offset[1:], d.offset[:])
	d.offset[0], d.length = offset, length
	return d.copyMatch(length, offset)
}

func (d *decoder) copyRepeated(i int) error {
	offset := d.offset[i]
	copy(d.offset[1:i+1], d.offset[:i])
	d.offset[0] = offset
	slot, err := d.lengths.readSym(&d.br)
	if err != nil {
		return err
	}
	if d.length, err = d.slotToLength(slot); err != nil {
		return err
	}
	return d.copyMatch(d.length, offset)
}

func (d *decoder) readFilter() error {
	number := func() (int, error) {
		n, err := d.br.readBits(2)
		v := 0
		for i := 0; i <= n && err == nil; i++ {
			var b int
			b, err = d.br.readBits(8)
			v |= b << (8 * i)
		}
		return v, err
	}
	offset, err := number()
	if err != nil {
		return err
	}
	f := filter{start: d.pos + int64(offset)}
	if f.length, err = number(); err != nil {
		return err
	}
	if f.kind, err = d.br.readBits(3); err != nil {
		return err
	}
	if f.kind == 0 {
		if f.params, err = d.br.readBits(5); err != nil {
			return err
		}
		f.params++
	}
	if f.kind > 3 || f.length > maxFilterSize || f.end() > d.size || len(d.filters) >= maxFilters {
		return ErrCorrupt
	}
	if n := len(d.filters); n > 0 {
		last := d.filters[n-1]
		if f.start < last.end() && (f.start != last.start || f.length != last.length) {
			return ErrCorrupt
		}
		if n >= maxChain && f.start == d.filters[n-maxChain].start {
			return ErrCorrupt
		}
	}
	if f.length > 0 {
		d.filters = append(d.filters, f)
	}
	return nil
}

// decode adds about chunkSize bytes to raw.
func (d *decoder) decode() error {
	from := d.pos
	for target := min(from+chunkSize, d.size); d.pos < target; {
		if !d.inBlock {
			if d.lastBlock {
				return ErrCorrupt // ends before the file does
			}
			if d.atBlock != nil {
				if err := d.atBlock(); err != nil {
					return err
				}
			}
			if err := d.readBlockHeader(); err != nil {
				return noEOF(err)
			}
			d.inBlock = true
		}
		sym, err := d.main.readSym(&d.br)
		if err == io.EOF {
			d.inBlock = false
			continue
		}
		switch {
		case err != nil:
		case sym < 256:
			d.win[d.w] = byte(sym)
			d.pos++
			if d.w++; d.w == len(d.win) {
				d.w = 0
			}
		case sym >= 262:
			err = d.copyNew(sym - 262)
		case sym >= 258:
			err = d.copyRepeated(sym - 258)
		case sym == 257:
			if d.length != 0 {
				err = d.copyMatch(d.length, d.offset[0])
			}
		default:
			err = d.readFilter()
		}
		if err != nil {
			return noEOF(err)
		}
	}
	n := int(d.pos - from)
	if i := d.w - n; i >= 0 {
		d.raw = append(d.raw, d.win[i:d.w]...)
	} else {
		d.raw = append(d.raw, d.win[len(d.win)+i:]...)
		d.raw = append(d.raw, d.win[:d.w]...)
	}
	if extra := d.pos - d.size; extra > 0 {
		d.raw = d.raw[:len(d.raw)-int(extra)]
	}
	return nil
}

// noEOF replaces the end of a block in the middle of something.
func noEOF(err error) error {
	if err == io.EOF {
		return ErrCorrupt
	}
	return err
}

// next returns the next piece of the file and its position. The piece is valid until
// the next call. It ends with io.EOF.
func (d *decoder) next() ([]byte, int64, error) {
	if d.used > 0 {
		d.raw = d.raw[:copy(d.raw, d.raw[d.used:])]
		d.rawAt += int64(d.used)
		d.used = 0
	}
	for {
		at := d.rawAt
		if len(d.raw) > 0 {
			if len(d.filters) == 0 || d.filters[0].start > at {
				d.used = len(d.raw)
				if len(d.filters) > 0 {
					d.used = int(min(int64(d.used), d.filters[0].start-at))
				}
				return d.raw[:d.used], at, nil
			}
			if f := d.filters[0]; len(d.raw) >= f.length {
				b := d.raw[:f.length]
				for len(d.filters) > 0 && d.filters[0].start == at {
					d.filters[0].apply(b)
					d.filters = d.filters[1:]
				}
				d.filterEnd = f.end()
				d.used = f.length
				return b, at, nil
			}
		}
		if d.pos >= d.size {
			if len(d.raw) > 0 {
				return nil, 0, ErrCorrupt
			}
			return nil, 0, io.EOF
		}
		if err := d.decode(); err != nil {
			return nil, 0, err
		}
	}
}

func (f filter) apply(b []byte) {
	switch f.kind {
	case 0:
		in := append([]byte(nil), b...)
		i := 0
		for channel := range f.params {
			var c byte
			for k := channel; k < len(b); k += f.params {
				c -= in[i]
				i++
				b[k] = c
			}
		}
	case 3:
		for i := 0; i+3 < len(b); i += 4 {
			if b[i+3] == 0xeb { // BL
				n := uint32(b[i]) | uint32(b[i+1])<<8 | uint32(b[i+2])<<16
				n -= uint32(f.start+int64(i)) / 4
				b[i], b[i+1], b[i+2] = byte(n), byte(n>>8), byte(n>>16)
			}
		}
	default:
		const fileSize = 0x1000000
		for i := 0; i+4 < len(b); i++ {
			if b[i] != 0xe8 && (f.kind != 2 || b[i] != 0xe9) {
				continue
			}
			i++
			offset := uint32((f.start + int64(i)) % fileSize)
			address := binary.LittleEndian.Uint32(b[i:])
			if address&0x80000000 != 0 {
				if (address+offset)&0x80000000 == 0 {
					binary.LittleEndian.PutUint32(b[i:], address+fileSize)
				}
			} else if address < fileSize {
				binary.LittleEndian.PutUint32(b[i:], address-offset)
			}
			i += 3
		}
	}
}
