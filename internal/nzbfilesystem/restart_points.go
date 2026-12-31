package nzbfilesystem

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kipsilabs/altmount/internal/compressed/rar5"
	"github.com/kipsilabs/altmount/internal/importer/parser/fileinfo"
	"github.com/kipsilabs/altmount/internal/utils"
)

// Restart points let a compressed RAR5 file be read from the middle, without
// downloading and unpacking all of it first (see package rar5). They are saved
// whenever a file is unpacked in full: when it is opened for the first time, or after
// its import by RunRestartPoints. Each has a name derived from the file's content and
// a second file next to it with the path of an imported file that uses it.
const (
	pointsExt     = ".points"
	pointsPathExt = ".path"

	// maxDecoders limits the memory: a decoder takes 32 MB for most files, and at
	// most 128 MB.
	maxDecoders     = 8
	decoderIdleTime = 30 * time.Second

	pointsSweepInterval = 6 * time.Hour
	// Files younger than this are not removed, as their import may still be going on.
	pointsMinAge = 24 * time.Hour
)

func pointsFile(dir string, key unpackKey) string {
	return filepath.Join(dir, hex.EncodeToString(key[:])+pointsExt)
}

// restartable tells whether restart points are used for the file. For one shorter than
// the distance between two points they would be of no use.
func (f *unpackedFile) restartable() (rar5.File, bool) {
	if f.pointsDir == "" || f.pointsDistance <= 0 || f.size <= f.pointsDistance {
		return rar5.File{}, false
	}
	return rar5.ParseHeader(f.compression.RarHeader, f.size)
}

func (f *unpackedFile) unpackWithPoints(file rar5.File, packed io.Reader, w io.Writer) error {
	at := pointsFile(f.pointsDir, f.key)
	pointsErr, err := file.Unpack(packed, w, at, f.pointsDistance)
	if err != nil {
		return err
	}
	if pointsErr == nil {
		f.rememberPath(at)
	} else if errors.Is(pointsErr, rar5.ErrTooLarge) {
		slog.InfoContext(f.ctx, "Compressed file gets no restart points, as they would take too much space", "file", f.name)
	} else {
		slog.WarnContext(f.ctx, "Failed to save restart points", "file", f.name, "error", pointsErr)
	}
	return nil
}

// rememberPath saves which file the points at the given path are for.
func (f *unpackedFile) rememberPath(points string) {
	name := strings.TrimSuffix(points, pointsExt) + pointsPathExt
	if old, err := os.ReadFile(name); err == nil && string(old) == f.name {
		return
	}
	if err := os.WriteFile(name, []byte(f.name), 0o600); err != nil {
		slog.WarnContext(f.ctx, "Failed to save the path for restart points", "file", f.name, "error", err)
	}
}

// packedSource notes download errors, as opposed to bad packed bytes.
type packedSource struct {
	*MetadataVirtualFile
	err error
}

func (s *packedSource) Read(p []byte) (int, error) {
	n, err := s.MetadataVirtualFile.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

func (s *packedSource) Seek(offset int64, whence int) (int64, error) {
	n, err := s.MetadataVirtualFile.Seek(offset, whence)
	if err != nil {
		s.err = err
	}
	return n, err
}

// pointsReader reads one open file from its restart points.
type pointsReader struct {
	busy   chan struct{} // holds one element while the fields below are in use
	file   *os.File
	r      *rar5.Reader
	src    *packedSource
	idle   *time.Timer
	closed bool

	lastRead time.Time // guarded by decoders.mu
}

// decoders holds the readers with a running decoder.
var decoders = struct {
	mu      sync.Mutex
	running map[*pointsReader]struct{}
}{running: map[*pointsReader]struct{}{}}

// openPoints returns nil if the file has no usable restart points, or is there unpacked.
func (f *unpackedFile) openPoints() *pointsReader {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.looked || f.data != nil || f.ctx.Err() != nil {
		return f.points
	}
	file, ok := f.restartable()
	if !ok {
		f.looked = true
		return nil
	}
	if res, ok := unpacked.files.Get(f.key); ok && res.data != nil {
		return nil
	}
	f.looked = true
	at := pointsFile(f.pointsDir, f.key)
	points, err := os.Open(at)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(f.ctx, "Failed to open restart points", "file", f.name, "error", err)
		}
		return nil
	}
	src := &packedSource{MetadataVirtualFile: f.MetadataVirtualFile}
	var r *rar5.Reader
	info, err := points.Stat()
	if err == nil {
		r, err = rar5.NewReader(file, src, points, info.Size())
	}
	if err != nil {
		points.Close()
		f.removePoints(err)
		return nil
	}
	f.rememberPath(at)
	p := &pointsReader{busy: make(chan struct{}, 1), file: points, r: r, src: src}
	p.idle = time.AfterFunc(decoderIdleTime, p.stopIdle)
	f.points = p
	return p
}

func (f *unpackedFile) removePoints(reason error) {
	slog.WarnContext(f.ctx, "Restart points are damaged, unpacking the whole file", "file", f.name, "error", reason)
	if err := os.Remove(pointsFile(f.pointsDir, f.key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(f.ctx, "Failed to remove restart points", "file", f.name, "error", err)
	}
}

func (f *unpackedFile) closePoints() {
	f.mu.Lock()
	p := f.points
	f.points = nil
	f.mu.Unlock()
	if p != nil {
		p.close()
	}
}

// readFromPoints returns usable = false if the file must be unpacked as a whole.
//
// ponytail: ctx does not stop a read that has begun, only closing the file does. It
// ends after at most one distance between points.
func (f *unpackedFile) readFromPoints(ctx context.Context, b []byte, off int64) (n int, usable bool, err error) {
	p := f.openPoints()
	if p == nil {
		return 0, false, nil
	}
	if len(b) == 0 {
		return 0, true, nil
	}
	if off >= f.size {
		return 0, true, io.EOF
	}
	n, err = p.readAt(ctx, f.ctx, b, off)
	if f.ctx.Err() != nil {
		return n, true, ErrFileClosed
	}
	if errors.Is(err, rar5.ErrPoints) || errors.Is(err, rar5.ErrCorrupt) {
		f.removePoints(err)
		f.closePoints()
		return 0, false, nil
	}
	return n, true, err
}

func (p *pointsReader) readAt(ctx, fileCtx context.Context, b []byte, off int64) (int, error) {
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-fileCtx.Done():
		return 0, ErrFileClosed
	}
	if p.closed {
		return 0, rar5.ErrPoints // another read has found them to be damaged
	}
	if err := p.startDecoder(ctx, fileCtx); err != nil {
		return 0, err
	}
	p.src.err = nil
	n, err := p.r.ReadAt(b, off)
	if p.src.err != nil {
		err = p.src.err
	}
	if p.r.Running() {
		p.idle.Reset(decoderIdleTime)
	} else {
		p.stop()
	}
	return n, err
}

// startDecoder waits until the reader may have a decoder. If there are too many, the
// one that was not used for the longest time is stopped.
func (p *pointsReader) startDecoder(ctx, fileCtx context.Context) error {
	for !p.tryStartDecoder() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-fileCtx.Done():
			return ErrFileClosed
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

func (p *pointsReader) tryStartDecoder() bool {
	decoders.mu.Lock()
	defer decoders.mu.Unlock()
	p.lastRead = time.Now()
	if _, ok := decoders.running[p]; ok {
		return true
	}
	if len(decoders.running) >= maxDecoders {
		var oldest *pointsReader
		for o := range decoders.running {
			if len(o.busy) == 0 && (oldest == nil || o.lastRead.Before(oldest.lastRead)) {
				oldest = o
			}
		}
		if oldest == nil {
			return false
		}
		select {
		case oldest.busy <- struct{}{}:
			oldest.r.Stop()
			<-oldest.busy
			delete(decoders.running, oldest)
		default:
			return false
		}
	}
	decoders.running[p] = struct{}{}
	return true
}

// stop frees the decoder. The caller holds busy.
func (p *pointsReader) stop() {
	p.idle.Stop()
	p.r.Stop()
	decoders.mu.Lock()
	delete(decoders.running, p)
	decoders.mu.Unlock()
}

func (p *pointsReader) stopIdle() {
	select {
	case p.busy <- struct{}{}:
		p.stop()
		<-p.busy
	default: // the read sets the timer again
	}
}

func (p *pointsReader) close() {
	p.busy <- struct{}{}
	p.stop()
	p.closed = true
	p.file.Close()
	<-p.busy
}

// QueueRestartPoints makes RunRestartPoints create the points of imported files.
// Folders stand for all files in them.
//
// ponytail: the queue is lost on a restart. Files then get their points when they are
// opened for the first time.
func (nfs *NzbFilesystem) QueueRestartPoints(ctx context.Context, paths []string) {
	mrf := nfs.remoteFile
	cfg := mrf.configGetter()
	if mrf.restartDir == "" || cfg.GetImportRestartPointDistance() == 0 || !cfg.GetImportCreateRestartPoints() {
		return
	}
	for _, p := range paths {
		select {
		case mrf.restartQueue <- p:
		default:
			slog.WarnContext(ctx, "Too many files wait for restart points, they are created when the file is opened", "path", p)
		}
	}
}

// RunRestartPoints creates the points of queued files one after the other, and removes
// those that no file uses any more. It returns when ctx is done.
func (nfs *NzbFilesystem) RunRestartPoints(ctx context.Context) {
	mrf := nfs.remoteFile
	if mrf.restartDir == "" {
		return
	}
	mrf.sweepRestartPoints(ctx)
	ticker := time.NewTicker(pointsSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mrf.sweepRestartPoints(ctx)
		case p := <-mrf.restartQueue:
			mrf.walkFiles(ctx, normalizePath(p), func(name string) {
				if !fileinfo.IsVideoFile(name) {
					return
				}
				if err := mrf.createRestartPoints(ctx, name); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "Failed to create restart points", "file", name, "error", err)
				}
			})
		}
	}
}

// walkFiles calls visit for the file name, or all files in the folder name.
func (mrf *MetadataRemoteFile) walkFiles(ctx context.Context, name string, visit func(string)) {
	if ctx.Err() != nil {
		return
	}
	if mrf.metadataService.FileExists(name) {
		visit(name)
		return
	}
	dirs, files, err := mrf.metadataService.ListDirectoryAll(name)
	if err != nil {
		slog.WarnContext(ctx, "Failed to list folder", "folder", name, "error", err)
		return
	}
	for _, f := range files {
		if ctx.Err() == nil {
			visit(path.Join(name, f))
		}
	}
	for _, d := range dirs {
		mrf.walkFiles(ctx, path.Join(name, d.Name()), visit)
	}
}

// createRestartPoints downloads and unpacks a file once, if it can have restart points
// and has none.
func (mrf *MetadataRemoteFile) createRestartPoints(ctx context.Context, name string) error {
	cfg := mrf.configGetter()
	if cfg.GetImportRestartPointDistance() == 0 || !cfg.GetImportCreateRestartPoints() {
		return nil // switched off meanwhile
	}
	ctx = context.WithValue(ctx, utils.SuppressStreamTrackingKey, true)
	ctx = context.WithValue(ctx, utils.ImportPriorityKey, true)
	ok, file, err := mrf.OpenFile(ctx, name)
	if err != nil || !ok {
		return err
	}
	defer file.Close()
	f, ok := file.(*unpackedFile)
	if !ok {
		return nil
	}
	if _, ok := f.restartable(); !ok {
		return nil
	}
	if _, err := os.Stat(pointsFile(f.pointsDir, f.key)); err == nil {
		return nil
	}
	start := time.Now()
	src, err := f.decodeTo(io.Discard)
	if err = errors.Join(src.err, err); err != nil {
		return err
	}
	slog.InfoContext(ctx, "Unpacked compressed file to create restart points", "file", name,
		"size", f.size, "duration", time.Since(start).Round(time.Second))
	return nil
}

// usesPoints returns an error if that could not be found out.
func (mrf *MetadataRemoteFile) usesPoints(name string, key string) (bool, error) {
	if !mrf.metadataService.FileExists(name) {
		return false, nil
	}
	meta, err := mrf.metadataService.ReadFileMetadata(name)
	if err != nil {
		return false, err
	}
	if meta == nil || meta.Compression == nil {
		return false, nil
	}
	k, err := contentKey(meta)
	return hex.EncodeToString(k[:]) == key, err
}

// sweepRestartPoints removes points that no file uses any more.
func (mrf *MetadataRemoteFile) sweepRestartPoints(ctx context.Context) {
	entries, err := os.ReadDir(mrf.restartDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "Failed to list restart points", "error", err)
		}
		return
	}
	bySize := map[int64][]string{} // unpacked size to keys without a known file
	var remove []string
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < pointsMinAge {
			continue
		}
		name := filepath.Join(mrf.restartDir, e.Name())
		key, isPoints := strings.CutSuffix(e.Name(), pointsExt)
		if !isPoints {
			// A left over temporary file, or the path for points that are gone.
			key, isPath := strings.CutSuffix(name, pointsPathExt)
			if _, err := os.Stat(key + pointsExt); !isPath || errors.Is(err, fs.ErrNotExist) {
				remove = append(remove, name)
			}
			continue
		}
		if user, err := os.ReadFile(filepath.Join(mrf.restartDir, key+pointsPathExt)); err == nil {
			if used, err := mrf.usesPoints(string(user), key); used || err != nil {
				continue
			}
		}
		file, err := describePoints(name)
		if err != nil {
			remove = append(remove, name)
			continue
		}
		bySize[file.Size] = append(bySize[file.Size], key)
	}
	if len(bySize) > 0 {
		// The file may have been moved. Its size tells which ones to look at.
		mrf.walkFiles(ctx, RootPath, func(name string) {
			lite, err := mrf.metadataService.ReadFileMetadataLite(name)
			if err != nil || lite == nil || len(bySize[lite.FileSize]) == 0 {
				return
			}
			bySize[lite.FileSize] = slices.DeleteFunc(bySize[lite.FileSize], func(key string) bool {
				used, err := mrf.usesPoints(name, key)
				if used {
					if err := os.WriteFile(filepath.Join(mrf.restartDir, key+pointsPathExt), []byte(name), 0o600); err != nil {
						slog.WarnContext(ctx, "Failed to save the path for restart points", "file", name, "error", err)
					}
				}
				return used || err != nil
			})
		})
		if ctx.Err() != nil {
			return
		}
	}
	for _, keys := range bySize {
		for _, key := range keys {
			remove = append(remove, filepath.Join(mrf.restartDir, key+pointsExt), filepath.Join(mrf.restartDir, key+pointsPathExt))
		}
	}
	for _, name := range remove {
		if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "Failed to remove restart points", "error", err)
		}
	}
}

func describePoints(name string) (rar5.File, error) {
	f, err := os.Open(name)
	if err != nil {
		return rar5.File{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return rar5.File{}, err
	}
	return rar5.Describe(f, info.Size())
}
