package rar

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/javi11/rardecode/v2"
	concpool "github.com/sourcegraph/conc/pool"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/errors"
	"github.com/kipsilabs/altmount/internal/importer/archive"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/usenet"
)

// partialSet lets rardecode list a volume set with missing volumes: it serves an
// empty volume for each missing one, so files on both sides of a gap are found.
type partialSet struct {
	fs.FS
	run    *archive.PartialImport
	depth  int
	key    string
	scheme rarScheme
	start  int // number of the first volume
	last   int // highest volume present
	// present maps the usable volumes to their first bytes.
	present map[int][]byte
	first   string // name of the first volume, which may be an empty one
	// orphans are the files that a volume after a gap continues.
	orphans []string
}

const (
	volumeHeadSize = 4 << 10
	maxVolumeSpan  = 10_000 // rardecode follows no more volumes than this
)

// newPartialSet returns nil unless this is a partial import.
func (rh *rarProcessor) newPartialSet(ctx context.Context, fsys fs.FS, names []string, depth, workers int) (*partialSet, error) {
	run := archive.PartialImportFrom(ctx)
	if !run.IsActive() {
		return nil, nil
	}
	s := &partialSet{FS: fsys, run: run, depth: depth, present: make(map[int][]byte)}
	numbers := make(map[int]string)
	for i, name := range names {
		key, ok := SetKey(name)
		scheme, num, okNum := rarVolumeNumber(name)
		if i == 0 {
			s.key, s.scheme = key, scheme
		}
		if !ok || !okNum || key != s.key || scheme != s.scheme || num > maxVolumeSpan || numbers[num] != "" {
			return nil, s.fail(fmt.Sprintf("the name %q does not fit its other volumes", name))
		}
		numbers[num] = name
	}
	if s.scheme != schemeRoll && numbers[0] == "" {
		s.start = 1
	}

	var mu sync.Mutex
	p := concpool.New().WithErrors().WithFirstError().WithMaxGoroutines(workers)
	for num, name := range numbers {
		p.Go(func() error {
			head, err := readHead(ctx, fsys, name)
			if err != nil && !usenet.IsArticleNotFound(err) {
				return err
			}
			if err == nil {
				mu.Lock()
				defer mu.Unlock()
				s.present[num] = head
			}
			return nil
		})
	}
	if err := p.Wait(); err != nil {
		return nil, fmt.Errorf("failed to read RAR volume: %w", err)
	}
	if len(s.present) == 0 {
		return nil, s.fail("no volume is readable")
	}

	for num, head := range s.present {
		s.last = max(s.last, num)
		if s.present[num-1] != nil || num <= s.start {
			continue
		}
		name, err := compressed.ContinuedFile(head)
		if err != nil {
			return nil, s.fail(fmt.Sprintf("cannot tell what volume %q continues: %v", numbers[num], err))
		}
		if name != "" {
			s.orphans = append(s.orphans, name)
		}
	}
	s.first = numbers[s.start]
	if s.first == "" {
		// Keep the case of the real names: SetKey is the lowercased base name.
		base := filepath.Base(names[0])
		s.first = canonicalVolumeName(base[:min(len(s.key), len(base))], s.scheme, s.start)
	}
	return s, nil
}

func readHead(ctx context.Context, fsys fs.FS, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, volumeHeadSize)
	n, err := io.ReadFull(f, head)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return head[:n], err
}

func (s *partialSet) fail(reason string) error {
	return errors.NewNonRetryableError(fmt.Sprintf("cannot use what is left of RAR set %q: %s", s.key, reason), nil)
}

// lose records a member that is left out. It does nothing on a nil set.
func (s *partialSet) lose(name string) {
	if s != nil {
		s.run.Lose(name, s.depth)
	}
}

func (s *partialSet) Open(name string) (fs.File, error) {
	scheme, num, ok := rarVolumeNumber(name)
	if key, _ := SetKey(name); !ok || key != s.key || scheme != s.scheme || s.present[num] != nil {
		return s.FS.Open(name)
	}
	if num < s.start || num > s.last {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	for _, head := range s.present {
		return emptyVolume{bytes.NewReader(compressed.EmptyVolume(head, num == s.start, s.scheme != schemeRoll))}, nil
	}
	return nil, fs.ErrNotExist
}

// emptyVolume is an in-memory fs.File.
type emptyVolume struct{ *bytes.Reader }

func (emptyVolume) Close() error                 { return nil }
func (v emptyVolume) Stat() (fs.FileInfo, error) { return emptyVolumeInfo(v.Size()), nil }

type emptyVolumeInfo int64

func (emptyVolumeInfo) Name() string       { return "" }
func (i emptyVolumeInfo) Size() int64      { return int64(i) }
func (emptyVolumeInfo) Mode() fs.FileMode  { return 0o444 }
func (emptyVolumeInfo) ModTime() time.Time { return time.Time{} }
func (emptyVolumeInfo) IsDir() bool        { return false }
func (emptyVolumeInfo) Sys() any           { return nil }

// keepIntact returns the files that miss no data and records the others as lost.
func (rh *rarProcessor) keepIntact(ctx context.Context, s *partialSet, files []rardecode.ArchiveFileInfo, headerErrs map[memberKey]error, workers int) ([]rardecode.ArchiveFileInfo, error) {
	intact := make([]bool, len(files))
	p := concpool.New().WithErrors().WithFirstError().WithMaxGoroutines(workers)
	for i, af := range files {
		p.Go(func() (err error) {
			if err = ctx.Err(); err == nil {
				intact[i], err = s.isIntact(af, headerErrs[keyOf(af)])
			}
			return err
		})
	}
	if err := p.Wait(); err != nil {
		return nil, err
	}

	var kept []rardecode.ArchiveFileInfo
	names := make(map[string]struct{})
	for i, af := range files {
		if intact[i] {
			kept = append(kept, af)
			names[af.Name] = struct{}{}
		} else {
			s.lose(af.Name)
		}
	}
	for _, name := range s.orphans {
		if _, ok := names[name]; !ok {
			s.lose(name)
		}
	}
	missing := s.last - s.start + 1 - len(s.present)
	s.run.AddSet(s.key, s.depth, missing > 0 || len(kept) < len(files))
	rh.log.InfoContext(ctx, "Looked for intact files in incomplete RAR set",
		"set", s.key, "missing_volumes", missing, "files", len(files), "intact_files", len(kept))
	return kept, nil
}

// isIntact reports whether a file is whole. rardecode joins the parts of a file by
// name only, so a gap within it, or a second file of the same name, must show here.
func (s *partialSet) isIntact(af rardecode.ArchiveFileInfo, headerErr error) (bool, error) {
	if stderrors.Is(headerErr, compressed.ErrIncomplete) || usenet.IsArticleNotFound(headerErr) {
		return false, nil
	}
	for i := 1; i < len(af.Parts); i++ {
		_, a, _ := rarVolumeNumber(af.Parts[i-1].Path)
		if _, b, _ := rarVolumeNumber(af.Parts[i].Path); b != a+1 {
			return false, nil
		}
	}
	if !af.Compressed {
		padding := af.TotalPackedSize - af.TotalUnpackedSize
		return padding == 0 || af.AnyEncrypted && padding > 0 && padding < 16, nil
	}
	// The whole packed size is not recorded, but each part says if another follows.
	for i := range len(af.Parts) - 1 {
		_, err := readPartHeader(s, af, i)
		if err == nil || usenet.IsArticleNotFound(err) {
			return false, nil
		}
		if !stderrors.Is(err, compressed.ErrIncomplete) {
			return false, err
		}
	}
	return true, nil
}

// listMembers decides which files of a listed archive are imported and how the
// compressed ones are unpacked. set is nil unless this is a partial import.
func (rh *rarProcessor) listMembers(ctx context.Context, fsys fs.FS, set *partialSet, files []rardecode.ArchiveFileInfo, workers int) ([]rardecode.ArchiveFileInfo, map[memberKey]*metapb.Compression, error) {
	compressions, headerErrs := rh.readCompressions(ctx, fsys, files, workers)
	err := ctx.Err()
	if err == nil && set != nil {
		files, err = rh.keepIntact(ctx, set, files, headerErrs, workers)
	}
	if err != nil {
		return nil, nil, err
	}
	if left := archive.LeftOutFrom(ctx); left != nil && set == nil {
		files = leaveOutCompressed(left, files, compressions, headerErrs)
	}
	if err := rh.checkForCompressedFiles(files, compressions); err != nil {
		for _, af := range files {
			if e := headerErrs[keyOf(af)]; e != nil && !stderrors.Is(e, compressed.ErrUnsupported) {
				// Not unsupported, it just could not be looked at.
				return nil, nil, fmt.Errorf("failed to read the header of %s: %w", af.Name, e)
			}
		}
		return nil, nil, err
	}
	return files, compressions, nil
}

// leaveOutCompressed drops the files that cannot be unpacked on open. If only
// sidecars would remain it returns all files, which fails the archive.
func leaveOutCompressed(left *archive.LeftOut, files []rardecode.ArchiveFileInfo, compressions map[memberKey]*metapb.Compression, headerErrs map[memberKey]error) []rardecode.ArchiveFileInfo {
	var kept []rardecode.ArchiveFileInfo
	var dropped []string
	usable := false
	for _, af := range files {
		// Any other header error may be gone on the next try.
		err := headerErrs[keyOf(af)]
		if af.Compressed && compressions[keyOf(af)] == nil && (err == nil || stderrors.Is(err, compressed.ErrUnsupported)) {
			if !archive.IsSidecar(af.Name) {
				dropped = append(dropped, af.Name)
			}
			continue
		}
		kept = append(kept, af)
		usable = usable || !archive.IsSidecar(af.Name)
	}
	left.Add(dropped...)
	if !usable {
		return files
	}
	return kept
}
