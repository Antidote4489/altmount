package archive

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/pool"
)

// MaxNestingDepth caps how many archives inside archives are unpacked.
const MaxNestingDepth = 5

// ZipEntry is a stored or small deflated zip member. Offset is the absolute
// position of its data within the outermost zip, so callers can map it straight
// onto that zip's segments.
type ZipEntry struct {
	Name        string // cleaned relative path inside the zip
	Offset      int64
	Size        int64
	PackedSize  int64
	Compression *metapb.Compression // nil for stored members
}

// IsZipName reports whether name has a .zip extension.
func IsZipName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".zip")
}

// ListZipEntries lists the usable members of the zip in ra. Stored members
// that are zips themselves are listed recursively (up to MaxNestingDepth); one
// that fails to parse is returned as a plain entry. skipped counts members
// that are encrypted, or compressed and not fit for unpacking on open; if one of
// those is media or an archive, the zip as a whole is rejected, unless ctx allows to
// leave it out (see LeftOut) and something else than sidecars remains.
func ListZipEntries(ctx context.Context, ra io.ReaderAt, size int64, limits config.UnpackLimits) (entries []ZipEntry, skipped int, err error) {
	return listZipEntries(ctx, ra, size, limits, 0, "", 0)
}

func listZipEntries(ctx context.Context, ra io.ReaderAt, size int64, limits config.UnpackLimits, base int64, dir string, depth int) ([]ZipEntry, int, error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, 0, err
	}
	var out []ZipEntry
	var unsupported error
	left := LeftOutFrom(ctx)
	skipped := 0
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, skipped, err
		}
		if f.FileInfo().IsDir() {
			continue
		}
		size, packed := int64(f.UncompressedSize64), int64(f.CompressedSize64)
		var comp *metapb.Compression
		if f.Method == zip.Deflate && CanUnpackOnOpen(limits, f.Name, packed, size) {
			comp = &metapb.Compression{PackedSize: packed, Crc32: f.CRC32}
		}
		if f.Flags&0x1 != 0 || (comp == nil && (f.Method != zip.Store || packed != size)) {
			// Leaving out the payload would import a zip as just its cover image.
			if IsStreamableOrMediaFile(f.Name) || IsZipName(f.Name) {
				unsupported = fmt.Errorf("zip entry %q is encrypted, or compressed and cannot be unpacked", f.Name)
				if left == nil {
					return nil, skipped, unsupported
				}
				left.Add(f.Name)
			}
			skipped++
			continue
		}
		off, err := f.DataOffset()
		if err != nil {
			return nil, skipped, err
		}
		e := ZipEntry{
			// Rooted Clean drops any "../" so names never escape the archive.
			Name:        path.Join(dir, strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(f.Name, `\`, "/")), "/")),
			Offset:      base + off,
			Size:        size,
			PackedSize:  packed,
			Compression: comp,
		}
		if comp == nil && depth+1 < MaxNestingDepth && IsZipName(e.Name) {
			nested, n, err := listZipEntries(ctx, io.NewSectionReader(ra, off, e.Size), e.Size, limits, e.Offset, path.Dir(e.Name), depth+1)
			skipped += n
			if err == nil && len(nested) > 0 {
				out = append(out, nested...)
				continue
			}
		}
		out = append(out, e)
	}
	if unsupported != nil && !slices.ContainsFunc(out, func(e ZipEntry) bool { return !IsSidecar(e.Name) }) {
		return nil, skipped, unsupported
	}
	return out, skipped, nil
}

// ExtractRarsFunc unpacks the RAR sets found in contents. It returns the files
// they contain, and everything that was not (or could not be) unpacked.
type ExtractRarsFunc func(ctx context.Context, contents []Content) (extracted, rest []Content)

// ExpandNestedArchives unpacks stored zips and RAR sets among the members of an
// archive (RAR/7z), then whatever those contain, up to MaxNestingDepth rounds. The
// zips of a round are unpacked together before looking for RAR sets, since old
// scene releases ship one RAR volume per zip. Anything unreadable is kept as-is,
// except that a RAR set returned with Content.Err fails the import.
func ExpandNestedArchives(ctx context.Context, contents []Content, poolManager pool.Manager, maxPrefetch int, readTimeout time.Duration, limits config.UnpackLimits, extractRars ExtractRarsFunc) ([]Content, error) {
	var done []Content
	for round := range MaxNestingDepth {
		ctx := withDepth(ctx, 2+round)
		var members []Content
		for _, c := range contents {
			if c.IsDirectory || !IsZipName(c.Filename) {
				members = append(members, c)
				continue
			}
			expanded, skipped, err := expandZipContent(ctx, c, poolManager, maxPrefetch, readTimeout, limits)
			if err != nil || len(expanded) == 0 {
				slog.WarnContext(ctx, "Keeping zip file unexpanded", "file", c.Filename, "skipped_entries", skipped, "error", err)
				done = append(done, c)
				continue
			}
			if skipped > 0 {
				slog.WarnContext(ctx, "Skipped unsupported zip entries", "file", c.Filename, "skipped_entries", skipped)
			}
			members = append(members, expanded...)
		}
		extracted, rest := extractRars(ctx, members)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, c := range rest {
			if c.Err != nil {
				return nil, c.Err
			}
		}
		done = append(done, rest...)
		contents = extracted
		if len(contents) == 0 {
			break
		}
	}
	return append(done, contents...), nil
}

func expandZipContent(ctx context.Context, c Content, poolManager pool.Manager, maxPrefetch int, readTimeout time.Duration, limits config.UnpackLimits) ([]Content, int, error) {
	cache := filesystem.NewImportSegmentCache(0)
	defer cache.LogStats(ctx, nil, "zip-structure")
	fsys := filesystem.NewDecryptingFileSystem(ctx, poolManager, []filesystem.DecryptingFileEntry{DecryptingEntry(c)}, maxPrefetch, readTimeout, cache)
	f, err := fsys.Open(c.Filename)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		return nil, 0, errors.New("zip source does not support seeking")
	}
	entries, skipped, err := ListZipEntries(ctx, &seekReaderAt{rs: rs}, c.Size, limits)
	if err != nil {
		return nil, skipped, err
	}
	contents, err := ZipEntriesToContents(c, entries)
	return contents, skipped, err
}

// ZipEntriesToContents maps zip entries onto the parent's storage.
func ZipEntriesToContents(c Content, entries []ZipEntry) ([]Content, error) {
	out := make([]Content, 0, len(entries))
	for _, e := range entries {
		nc := Content{
			InternalPath: path.Join(path.Dir(strings.ReplaceAll(c.InternalPath, `\`, "/")), e.Name),
			Filename:     path.Base(e.Name),
			Size:         e.Size,
			PackedSize:   e.PackedSize,
			Compression:  e.Compression,
			NzbdavID:     c.NzbdavID,
		}
		if sources := EncryptedSources(c); len(sources) > 0 {
			nested, err := SliceNestedSources(sources, e.Offset, e.PackedSize)
			if err != nil {
				return nil, err
			}
			nc.NestedSources = nested
		} else {
			segs, covered, err := SliceSegmentsForRange(c.Segments, e.Offset, e.PackedSize)
			if err != nil {
				return nil, err
			}
			if covered != e.PackedSize {
				return nil, errors.New("zip entry " + e.Name + " is not fully covered by segments")
			}
			nc.Segments = segs
		}
		out = append(out, nc)
	}
	return out, nil
}

// seekReaderAt adapts the decrypting ReadSeeker to the io.ReaderAt zip needs.
type seekReaderAt struct {
	mu sync.Mutex
	rs io.ReadSeeker
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.rs.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	n, err := io.ReadFull(s.rs, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}
