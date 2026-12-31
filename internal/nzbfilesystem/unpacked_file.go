package nzbfilesystem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"

	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/utils"
)

const (
	unpackCacheTTL = time.Hour
	// A hostile header can make one decoder allocate over 300 MB.
	maxUnpackers = 2
	// maxDecodeTime, plus the time a file takes at minDecodeSpeed, bounds the
	// decoder's own work, not counting downloads. RAR can carry small programs that
	// run for hours on a few KB of input.
	maxDecodeTime  = 2 * time.Minute
	minDecodeSpeed = 4 << 20 // bytes per second
	// decodeChunk keeps reads small, so a slow decoder soon reaches the next one,
	// where it can be stopped.
	decodeChunk = 64
)

// Unpacker decodes a compressed archive member of the given unpacked size to w.
type Unpacker func(c *metapb.Compression, size int64, packed io.Reader, w io.Writer) error

// unpackKey identifies packed bytes by content, not path, so a file re-imported
// under the same name never gets the old data.
type unpackKey [sha256.Size]byte

// unpackedData is an unpacked file on disk. It is deleted right after it was
// created, so the space is freed when the last user closes it, or AltMount dies.
type unpackedData struct {
	*os.File
	size int64

	mu   sync.Mutex
	refs int // the cache and each handle hold one
}

// acquire returns false if the file is already gone.
func (d *unpackedData) acquire() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refs == 0 {
		return false
	}
	d.refs++
	return true
}

func (d *unpackedData) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refs--; d.refs == 0 {
		d.Close()
		os.Remove(d.Name()) // only needed where an open file cannot be deleted
	}
}

// unpackResult is a finished run. err is set when the packed bytes are bad, so
// they are not downloaded again on every open.
type unpackResult struct {
	data *unpackedData
	err  error
}

// unpacked keeps recently unpacked files, so scanners that open a file several
// times do not download and unpack it each time.
//
// ponytail: files that are open while they are dropped from the cache take space on
// top of the configured cache size; refuse to open more if that ever fills a disk.
var unpacked = struct {
	mu    sync.Mutex
	files *expirable.LRU[unpackKey, unpackResult]
	group singleflight.Group
	slots chan struct{}
}{
	files: expirable.NewLRU(0, func(_ unpackKey, res unpackResult) {
		if res.data != nil {
			res.data.release()
		}
	}, unpackCacheTTL),
	slots: make(chan struct{}, maxUnpackers),
}

// makeRoom drops the oldest files until one of the given size fits into limit bytes,
// or none are left: a file larger than the whole cache is still kept.
func makeRoom(size, limit int64) {
	unpacked.mu.Lock()
	defer unpacked.mu.Unlock()
	for _, v := range unpacked.files.Values() {
		if v.data != nil {
			size += v.data.size
		}
	}
	for size > limit {
		_, v, ok := unpacked.files.RemoveOldest()
		if !ok {
			break
		}
		if v.data != nil {
			size -= v.data.size
		}
	}
}

// packedReader feeds the packed bytes to the decoder and stops it when the
// handle is closed or the decoder has used up its time.
type packedReader struct {
	ctx      context.Context
	r        io.Reader
	buf      []byte
	rest     []byte
	err      error // download error, as opposed to bad packed bytes
	lastRead time.Time
	left     time.Duration // of the decoder's time
	large    bool // reads need not be small, as the decoder cannot run programs
}

func (r *packedReader) Read(p []byte) (int, error) {
	r.left -= time.Since(r.lastRead)
	defer func() { r.lastRead = time.Now() }()
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.left < 0 {
		return 0, errors.New("unpacking takes too long")
	}
	if r.err != nil {
		return 0, r.err
	}
	if len(r.rest) == 0 {
		n, err := r.r.Read(r.buf)
		r.rest = r.buf[:n]
		if n == 0 {
			if err != nil && err != io.EOF {
				r.err = err
			}
			return 0, err
		}
	}
	if !r.large {
		p = p[:min(len(p), decodeChunk)]
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// packedTracker hides the reads of packed bytes from the stream statistics,
// which are about the unpacked file.
type packedTracker struct{ StreamTracker }

func (packedTracker) UpdateProgress(string, int64)       {}
func (packedTracker) UpdateCurrentOffset(string, int64)  {}
func (packedTracker) UpdateBufferedOffset(string, int64) {}

// unpackedFile serves a compressed archive member. The embedded file reads the
// packed bytes; the first read unpacks them whole to disk.
//
// ponytail: the first read waits for the whole file; serve what is already there if
// that is too slow for large ones, at the price of unverified data.
type unpackedFile struct {
	*MetadataVirtualFile
	compression *metapb.Compression
	size        int64
	modTime     time.Time
	key         unpackKey
	decode      Unpacker
	dir         string        // where unpacked files are kept
	cacheBytes  int64         // how much space they may take
	tracker     StreamTracker // nil when the stream is not tracked
	streamID    string

	pointsDir      string // where restart points are kept, "" if they are not used
	pointsDistance int64  // 0 if they are not used

	mu     sync.Mutex // guards the fields below
	pos    int64
	data   *unpackedData
	points *pointsReader // nil if the file has no restart points
	looked bool          // for restart points
}

// contentKey ignores everything that does not change the unpacked bytes.
func contentKey(m *metapb.FileMetadata) (unpackKey, error) {
	source, err := proto.MarshalOptions{Deterministic: true}.Marshal(&metapb.FileMetadata{
		FileSize:      m.FileSize,
		Encryption:    m.Encryption,
		AesKey:        m.AesKey,
		AesIv:         m.AesIv,
		SegmentData:   m.SegmentData,
		NestedSources: m.NestedSources,
		Compression:   m.Compression,
	})
	return sha256.Sum256(source), err
}

func newUnpackedFile(packed *MetadataVirtualFile, c *metapb.Compression, decode Unpacker, dir string, cacheBytes int64) (*unpackedFile, error) {
	f := &unpackedFile{
		MetadataVirtualFile: packed,
		compression:         c,
		size:                packed.meta.FileSize,
		modTime:             getFileModTime(packed.meta.ModifiedAt),
		decode:              decode,
		dir:                 dir,
		cacheBytes:          cacheBytes,
		streamID:            packed.streamID,
	}
	var err error
	f.key, err = contentKey(&metapb.FileMetadata{
		FileSize:      f.size,
		Encryption:    packed.meta.Encryption,
		AesKey:        packed.meta.AesKey,
		AesIv:         packed.meta.AesIv,
		SegmentData:   packed.meta.SegmentData,
		NestedSources: packed.meta.NestedSources,
		Compression:   c,
	})
	if err != nil {
		return nil, err
	}
	if packed.streamTracker != nil {
		if !packed.suppressTracking && packed.streamID != "" {
			f.tracker = packed.streamTracker
		}
		packed.streamTracker = packedTracker{packed.streamTracker}
	}
	packed.meta.FileSize = c.PackedSize
	packed.meta.Packed = true
	// A client's Range header refers to the unpacked file.
	packed.ctx = context.WithValue(packed.ctx, utils.RangeKey, "")
	return f, nil
}

// load returns the unpacked file.
func (f *unpackedFile) load(ctx context.Context) (*unpackedData, error) {
	for {
		if f.ctx.Err() != nil {
			return nil, ErrFileClosed
		}
		f.mu.Lock()
		data := f.data
		f.mu.Unlock()
		if data != nil {
			return data, nil
		}
		// Handles share one run. If the handle that runs it is closed, the others
		// start over.
		run := unpacked.group.DoChan(string(f.key[:]), f.unpack)
		var res singleflight.Result
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.ctx.Done():
			return nil, ErrFileClosed
		case res = <-run:
		}
		if errors.Is(res.Err, ErrFileClosed) {
			continue
		}
		if res.Err != nil {
			return nil, res.Err
		}
		if data := res.Val.(*unpackedData); data.acquire() {
			f.mu.Lock()
			if f.data == nil && f.ctx.Err() == nil {
				f.data, data = data, nil
			}
			f.mu.Unlock()
			if data != nil { // another read was faster, or the handle was closed
				data.release()
			}
		}
	}
}

// unpack returns ErrFileClosed if, and only if, this handle was closed.
func (f *unpackedFile) unpack() (any, error) {
	if res, ok := unpacked.files.Get(f.key); ok {
		return res.data, res.err
	}
	select {
	case unpacked.slots <- struct{}{}:
		defer func() { <-unpacked.slots }()
	case <-f.ctx.Done():
		return nil, ErrFileClosed
	}
	if f.decode == nil {
		return nil, errors.New("no decoder for compressed archive members")
	}
	makeRoom(f.size, f.cacheBytes)
	data, src, err := f.unpackToDisk()
	if f.ctx.Err() != nil {
		if data != nil {
			data.release()
		}
		return nil, ErrFileClosed
	}
	if err != nil {
		slog.ErrorContext(f.ctx, "Failed to unpack compressed file", "file", f.name, "error", err)
		if onDisk := (*fs.PathError)(nil); src.err != nil || errors.As(err, &onDisk) {
			return nil, fmt.Errorf("unpack: %w", errors.Join(src.err, err)) // may work next time
		}
	}
	unpacked.files.Add(f.key, unpackResult{data, err})
	return data, err
}

func (f *unpackedFile) unpackToDisk() (data *unpackedData, src *packedReader, err error) {
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return nil, &packedReader{}, err
	}
	file, err := os.CreateTemp(f.dir, "unpacked-*")
	if err != nil {
		return nil, &packedReader{}, err
	}
	os.Remove(file.Name())
	data = &unpackedData{File: file, size: f.size, refs: 1}
	if src, err = f.decodeTo(file); err != nil {
		data.release()
		return nil, src, err
	}
	return data, src, nil
}

// decodeTo unpacks the whole file to w and saves restart points on the way.
func (f *unpackedFile) decodeTo(w io.Writer) (src *packedReader, err error) {
	limit := maxDecodeTime + time.Duration(f.size/minDecodeSpeed)*time.Second
	src = &packedReader{ctx: f.ctx, r: f.MetadataVirtualFile, buf: make([]byte, 64<<10), lastRead: time.Now(), left: limit}
	if _, err = f.MetadataVirtualFile.Seek(0, io.SeekStart); err != nil {
		return src, err
	}
	if file, ok := f.restartable(); ok {
		src.large = true
		return src, f.unpackWithPoints(file, src, w)
	}
	return src, f.decode(f.compression, f.size, src, w)
}

// served reports n bytes sent from offset off to the stream statistics.
func (f *unpackedFile) served(off int64, n int) {
	if f.tracker != nil && n > 0 {
		f.tracker.UpdateProgress(f.streamID, int64(n))
		f.tracker.UpdateCurrentOffset(f.streamID, off+int64(n))
	}
}

// UnpacksOnRead tells callers that the first read fetches the whole file.
func (f *unpackedFile) UnpacksOnRead() bool { return f.openPoints() == nil }

func (f *unpackedFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	pos := f.pos
	f.mu.Unlock()
	n, err := f.ReadAtContext(f.ctx, p, pos)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos = pos + int64(n)
	if n > 0 {
		err = nil
	}
	return n, err
}

func (f *unpackedFile) ReadAt(p []byte, off int64) (int, error) {
	return f.ReadAtContext(f.ctx, p, off)
}

func (f *unpackedFile) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, ErrNegativeOffset
	}
	n, usable, err := f.readFromPoints(ctx, p, off)
	if !usable {
		var data *unpackedData
		if data, err = f.load(ctx); err != nil {
			return 0, err
		}
		n, err = f.readAt(data, p, off)
	}
	f.served(off, n)
	return n, err
}

// readAt reports a handle that was closed meanwhile as such.
func (f *unpackedFile) readAt(data *unpackedData, p []byte, off int64) (int, error) {
	n, err := data.ReadAt(p, off)
	if err != nil && err != io.EOF && f.ctx.Err() != nil {
		err = ErrFileClosed
	}
	return n, err
}

func (f *unpackedFile) Close() error {
	err := f.MetadataVirtualFile.Close() // stops load and reads from points, too
	f.closePoints()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data != nil {
		f.data.release()
		f.data = nil
	}
	return err
}

func (f *unpackedFile) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.pos
	case io.SeekEnd:
		offset += f.size
	default:
		return 0, ErrInvalidWhence
	}
	if offset < 0 {
		return 0, ErrSeekNegative
	}
	if offset > f.size {
		return 0, ErrSeekTooFar
	}
	f.pos = offset
	return offset, nil
}

func (f *unpackedFile) Stat() (fs.FileInfo, error) {
	return &MetadataFileInfo{name: filepath.Base(f.name), size: f.size, mode: 0644, modTime: f.modTime}, nil
}
