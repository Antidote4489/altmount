package rar5

import (
	"bufio"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
)

// ErrPoints means that a file with restart points is damaged or not for this file.
var ErrPoints = errors.New("rar5: unusable restart points")

// pointsMagic ends with the version. Change it whenever the format changes.
var pointsMagic = [8]byte{'A', 'M', 'R', 'A', 'R', '5', 0, 1}

// File describes a compressed file that was not encrypted or part of a solid archive.
type File struct {
	Size       int64 // unpacked
	Dictionary int64
	CRC        uint32 // of the unpacked file
}

// A points file holds, for each point, a deflated part with the decoder's state and
// the older bytes that are used until the next point, followed by the table of
// points and the footer. The start of the video is not listed as a point.
type (
	point struct {
		Out    int64 // position in the unpacked file
		Packed int64
		At     int64 // the point's part of the points file
		Length int64
		CRC    uint32 // of the part before it was deflated
	}
	footer struct {
		File  File
		Count uint32
		CRC   uint32 // of the table
		Magic [8]byte
	}
	state struct {
		Codes  [tableSize]byte
		Offset [4]int64
		Match  int64 // length of the last match
	}
)

var (
	pointSize  = int64(binary.Size(point{}))
	footerSize = int64(binary.Size(footer{}))
)

// Unpack writes the unpacked file to w and verifies its checksum. If distance is not
// 0, it then saves restart points at least that far apart as the file at path, unless
// they would take more than 1/20 of the unpacked size. A failure to save them is only
// reported by pointsErr.
func (f File) Unpack(packed io.Reader, w io.Writer, path string, distance int64) (pointsErr, err error) {
	// The input is untrusted; a decoder bug must not take the mount down.
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v", ErrCorrupt, v)
		}
	}()
	d := newDecoder(packed, make([]byte, windowSize(f.Dictionary, f.Size)), f.Size)
	var rec *recorder
	if distance > 0 {
		if rec, pointsErr = newRecorder(d, path, distance, f.Size/20); pointsErr == nil {
			defer rec.discard()
		}
	}
	sum := crc32.NewIEEE()
	for {
		b, _, err := d.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return pointsErr, fmt.Errorf("unpacked %d of %d bytes: %w", d.rawAt, f.Size, err)
		}
		sum.Write(b)
		if _, err := w.Write(b); err != nil {
			return pointsErr, err
		}
	}
	if sum.Sum32() != f.CRC {
		return pointsErr, fmt.Errorf("%w: bad checksum", ErrCorrupt)
	}
	if rec != nil {
		pointsErr = rec.save(f, path)
	}
	return pointsErr, nil
}

// ErrTooLarge means that restart points were not saved because of their size.
var ErrTooLarge = errors.New("rar5: restart points take too much space")

type recorder struct {
	d        *decoder
	distance int64
	limit    int64

	file   *os.File // nil after an error
	size   int64
	err    error
	points []point

	state state    // at the last point
	older []byte   // older[i] is the byte i+1 before the last point, if it is used
	used  []uint64 // bits for older
}

func newRecorder(d *decoder, path string, distance, limit int64) (*recorder, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "new-*")
	if err != nil {
		return nil, err
	}
	r := &recorder{d: d, distance: distance, limit: limit, file: file}
	d.atBlock = r.atBlock
	d.onCopy = r.onCopy
	return r, nil
}

// discard removes the temporary file, if it is still there.
func (r *recorder) discard() {
	if r.file != nil {
		r.file.Close()
		os.Remove(r.file.Name())
		r.file = nil
	}
	r.d.atBlock, r.d.onCopy = nil, nil
	r.older, r.used = nil, nil
}

// atBlock starts a new point if the last one is far enough away.
func (r *recorder) atBlock() error {
	d := r.d
	last := int64(0)
	if n := len(r.points); n > 0 {
		last = r.points[n-1].Out
	}
	if d.pos-last < r.distance {
		return nil
	}
	if n := len(d.filters); n > 0 && d.filters[n-1].end() > d.pos {
		return nil // the filter would be missing after a restart
	}
	if r.err = r.finishPoint(); r.err != nil {
		r.discard()
		return nil // unpacking goes on
	}
	if r.older == nil {
		r.older = make([]byte, len(d.win))
		r.used = make([]uint64, len(d.win)/64+1)
	}
	r.points = append(r.points, point{Out: d.pos, Packed: d.br.offset})
	r.state = state{Codes: d.codes, Match: int64(d.length)}
	for i, o := range d.offset {
		r.state.Offset[i] = int64(o)
	}
	return nil
}

func (r *recorder) onCopy(from int64, length int) {
	if len(r.points) == 0 {
		return
	}
	at := r.points[len(r.points)-1].Out
	for p, end := from, min(from+int64(length), at); p < end; p++ {
		// Behind the point, distances up to the window size plus what was decoded
		// since are possible, but never more than the window from the current position.
		i := int(at - p - 1)
		r.older[i] = r.d.win[p%int64(len(r.d.win))]
		r.used[i/64] |= 1 << (i % 64)
	}
}

// nextRun returns the first run of used bytes at or after i.
func (r *recorder) nextRun(i int) (from, to int) {
	find := func(i int, flip uint64) int {
		for i < len(r.older) {
			if w := (r.used[i/64] ^ flip) >> (i % 64); w != 0 {
				return min(i+bits.TrailingZeros64(w), len(r.older))
			}
			i = (i/64 + 1) * 64
		}
		return len(r.older)
	}
	from = find(i, 0)
	return from, find(from, ^uint64(0))
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += int64(n)
	return n, err
}

// finishPoint writes the last point, as it is known now which bytes it needs.
func (r *recorder) finishPoint() error {
	if len(r.points) == 0 {
		return nil
	}
	p := &r.points[len(r.points)-1]
	out := &countingWriter{w: r.file}
	deflate, err := flate.NewWriter(out, flate.DefaultCompression)
	if err != nil {
		return err
	}
	sum := crc32.NewIEEE()
	w := bufio.NewWriterSize(io.MultiWriter(deflate, sum), 32<<10)
	if err := binary.Write(w, binary.LittleEndian, r.state); err != nil {
		return err
	}
	// Runs go back from the point: how many bytes to skip, how many follow. A run of
	// length 0 is the end.
	var number [binary.MaxVarintLen64]byte
	end := 0
	for {
		from, to := r.nextRun(end)
		w.Write(number[:binary.PutUvarint(number[:], uint64(from-end))])
		w.Write(number[:binary.PutUvarint(number[:], uint64(to-from))])
		if from == to {
			break
		}
		w.Write(r.older[from:to])
		end = to
	}
	if err := errors.Join(w.Flush(), deflate.Close()); err != nil {
		return err
	}
	clear(r.used)
	p.At, p.Length, p.CRC = r.size, out.n, sum.Sum32()
	r.size += out.n
	if r.size+int64(len(r.points))*pointSize > r.limit {
		return ErrTooLarge
	}
	return nil
}

func (r *recorder) save(f File, path string) error {
	if r.err == nil {
		r.err = r.finishPoint()
	}
	if r.err != nil {
		return r.err
	}
	table, err := binary.Append(nil, binary.LittleEndian, r.points)
	if err != nil {
		return err
	}
	end, err := binary.Append(table, binary.LittleEndian, footer{
		File: f, Count: uint32(len(r.points)), CRC: crc32.ChecksumIEEE(table), Magic: pointsMagic,
	})
	if err != nil {
		return err
	}
	_, err = r.file.Write(end)
	if err := errors.Join(err, r.file.Close()); err != nil {
		return err
	}
	if err := os.Rename(r.file.Name(), path); err != nil {
		return err
	}
	r.file = nil
	return nil
}

// Reader unpacks from the restart point next to the wanted position. It is not safe
// for use by several goroutines.
type Reader struct {
	file   File
	packed io.ReadSeeker
	from   io.ReaderAt // the points file
	points []point

	d     *decoder
	next  int   // point that comes after the decoder's position
	start int64 // where the decoder was started
	piece []byte
	at    int64 // of piece
}

func readFooter(from io.ReaderAt, size int64) (end footer, err error) {
	if size < footerSize {
		return end, ErrPoints
	}
	if err := binary.Read(io.NewSectionReader(from, size-footerSize, footerSize), binary.LittleEndian, &end); err != nil {
		return end, pointsError(err)
	}
	if end.Magic != pointsMagic {
		return end, ErrPoints
	}
	return end, nil
}

// Describe returns the file that a points file of the given size is for.
func Describe(from io.ReaderAt, size int64) (File, error) {
	end, err := readFooter(from, size)
	return end.File, err
}

// NewReader reads the points of the file f from the points file of the given size.
// It returns ErrPoints if they cannot be used.
func NewReader(f File, packed io.ReadSeeker, from io.ReaderAt, size int64) (*Reader, error) {
	r := &Reader{file: f, packed: packed, from: from}
	end, err := readFooter(from, size)
	if err != nil {
		return nil, err
	}
	tableAt := size - footerSize - int64(end.Count)*pointSize
	if end.File != f || tableAt < 0 {
		return nil, ErrPoints
	}
	table := make([]byte, int64(end.Count)*pointSize)
	if _, err := from.ReadAt(table, tableAt); err != nil && err != io.EOF {
		return nil, pointsError(err)
	}
	if crc32.ChecksumIEEE(table) != end.CRC {
		return nil, ErrPoints
	}
	r.points = make([]point, end.Count)
	if _, err := binary.Decode(table, binary.LittleEndian, r.points); err != nil {
		return nil, pointsError(err)
	}
	last := point{}
	for _, p := range r.points {
		if p.Out <= last.Out || p.Out > f.Size || p.Packed <= last.Packed ||
			p.At != last.At+last.Length || p.Length <= 0 || p.Length > tableAt-p.At {
			return nil, ErrPoints
		}
		last = p
	}
	return r, nil
}

// Stop frees the decoder's memory. The next read starts a new one.
func (r *Reader) Stop() { r.d, r.piece = nil, nil }

// Running tells whether there is a decoder that takes memory.
func (r *Reader) Running() bool { return r.d != nil }

// load reads a point's state and puts its older bytes into the window.
func (r *Reader) load(p point) (*state, error) {
	d := r.d
	sum := crc32.NewIEEE()
	inflate := flate.NewReader(bufio.NewReaderSize(io.NewSectionReader(r.from, p.At, p.Length), 64<<10))
	in := bufio.NewReaderSize(io.TeeReader(inflate, sum), 64<<10)
	s := new(state)
	if err := binary.Read(in, binary.LittleEndian, s); err != nil {
		return nil, err
	}
	oldest := min(int64(len(d.win)), p.Out)
	var end int64 // distance before the point
	for {
		skip, err := binary.ReadUvarint(in)
		if err != nil {
			return nil, err
		}
		length, err := binary.ReadUvarint(in)
		if err != nil {
			return nil, err
		}
		if length == 0 {
			break
		}
		if skip > uint64(oldest-end) || length > uint64(oldest-end)-skip {
			return nil, ErrPoints
		}
		end += int64(skip)
		// The bytes are stored backwards.
		for left := int(length); left > 0; {
			chunk, err := in.Peek(min(left, 32<<10))
			if err != nil {
				return nil, err
			}
			i := int((p.Out - 1 - end) % int64(len(d.win)))
			for _, b := range chunk {
				d.win[i] = b
				if i--; i < 0 {
					i = len(d.win) - 1
				}
			}
			end += int64(len(chunk))
			left -= len(chunk)
			in.Discard(len(chunk))
		}
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		return nil, err
	}
	if sum.Sum32() != p.CRC {
		return nil, ErrPoints
	}
	for _, n := range s.Codes {
		if n > maxCodeLength {
			return nil, ErrPoints
		}
	}
	return s, nil
}

func pointsError(err error) error {
	if err == nil || errors.Is(err, ErrPoints) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPoints, err)
}

// restart puts the decoder at the point with the given index, or at the start for -1.
func (r *Reader) restart(i int) error {
	var win []byte
	if r.d != nil {
		win = r.d.win
	} else {
		win = make([]byte, windowSize(r.file.Dictionary, r.file.Size))
	}
	r.Stop()
	d := newDecoder(r.packed, win, r.file.Size)
	r.d = d
	r.next = i + 1
	r.start = 0
	if i >= 0 {
		p := r.points[i]
		s, err := r.load(p)
		if err != nil {
			return pointsError(err)
		}
		d.codes = s.Codes
		d.initTables()
		for i, o := range s.Offset {
			d.offset[i] = int(o)
		}
		d.length = int(s.Match)
		d.pos, d.rawAt, r.start = p.Out, p.Out, p.Out
		d.w = int(p.Out % int64(len(win)))
		d.br.offset = p.Packed
	}
	d.atBlock = func() error {
		if r.next == len(r.points) || d.pos < r.points[r.next].Out {
			return nil
		}
		if d.pos != r.points[r.next].Out || d.br.offset != r.points[r.next].Packed {
			return ErrPoints
		}
		r.next++
		_, err := r.load(r.points[r.next-1])
		return pointsError(err)
	}
	_, err := r.packed.Seek(d.br.offset, io.SeekStart)
	return err
}

// ReadAt fills p unless the file ends before. An error stops the decoder.
func (r *Reader) ReadAt(p []byte, off int64) (n int, err error) {
	// The input is untrusted; a decoder bug must not take the mount down.
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v", ErrCorrupt, v)
		}
		if err != nil && err != io.EOF {
			r.Stop()
		}
	}()
	if off < 0 {
		return 0, errors.New("rar5: negative offset")
	}
	for n < len(p) {
		if off >= r.file.Size {
			return n, io.EOF
		}
		c, err := r.read(p[n:], off)
		n += c
		off += int64(c)
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// read returns at least one byte or an error.
func (r *Reader) read(p []byte, off int64) (int, error) {
	if r.d != nil {
		d := r.d
		end := r.at + int64(len(r.piece))
		if off >= r.at && off < end {
			return copy(p, r.piece[off-r.at:]), nil
		}
		// What was read already is still in the window, unless a filter changed it.
		size := int64(len(d.win))
		if off < end && off >= max(r.start, d.filterEnd, d.pos-size) {
			i := off % size
			return copy(p[:min(int64(len(p)), end-off)], d.win[i:]), nil
		}
	}
	i, found := slices.BinarySearchFunc(r.points, off, func(p point, off int64) int {
		return int(min(max(p.Out-off, -1), 1))
	})
	if !found {
		i--
	}
	if r.d == nil || off < r.at || i >= r.next {
		if err := r.restart(i); err != nil {
			return 0, err
		}
		r.at = r.start
	}
	for off >= r.at+int64(len(r.piece)) {
		var err error
		if r.piece, r.at, err = r.d.next(); err != nil {
			return 0, noEOF(err)
		}
	}
	return copy(p, r.piece[off-r.at:]), nil
}

// Points returns the number of restart points.
func (r *Reader) Points() int { return len(r.points) }
