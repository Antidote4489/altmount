package archive

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kipsilabs/altmount/internal/importer/archive/iso"
	"github.com/kipsilabs/altmount/internal/pool"
)

// MaxZipDepth caps zip-in-zip recursion.
const MaxZipDepth = 4

// ZipEntry is a stored (uncompressed, unencrypted) zip member. Offset is the
// absolute position of its data within the outermost zip, so callers can map
// it straight onto that zip's segments.
type ZipEntry struct {
	Name   string // cleaned relative path inside the zip
	Offset int64
	Size   int64
}

// IsZipName reports whether name has a .zip extension.
func IsZipName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".zip")
}

// ZipStoredEntries lists the stored members of the zip in ra. Stored members
// that are zips themselves are listed recursively (up to MaxZipDepth); one
// that fails to parse is returned as a plain entry. skipped counts members
// that cannot be streamed (compressed or encrypted).
func ZipStoredEntries(ctx context.Context, ra io.ReaderAt, size int64) (entries []ZipEntry, skipped int, err error) {
	return zipStoredEntries(ctx, ra, size, 0, "", 0)
}

func zipStoredEntries(ctx context.Context, ra io.ReaderAt, size, base int64, dir string, depth int) ([]ZipEntry, int, error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, 0, err
	}
	var out []ZipEntry
	skipped := 0
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, skipped, err
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Method != zip.Store || f.Flags&0x1 != 0 || f.CompressedSize64 != f.UncompressedSize64 {
			skipped++
			continue
		}
		off, err := f.DataOffset()
		if err != nil {
			return nil, skipped, err
		}
		e := ZipEntry{
			// Rooted Clean drops any "../" so names never escape the archive.
			Name:   path.Join(dir, strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(f.Name, `\`, "/")), "/")),
			Offset: base + off,
			Size:   int64(f.UncompressedSize64),
		}
		if depth+1 < MaxZipDepth && IsZipName(e.Name) {
			nested, n, err := zipStoredEntries(ctx, io.NewSectionReader(ra, off, e.Size), e.Size, e.Offset, path.Dir(e.Name), depth+1)
			skipped += n
			if err == nil && len(nested) > 0 {
				out = append(out, nested...)
				continue
			}
		}
		out = append(out, e)
	}
	return out, skipped, nil
}

// ExpandZipContents replaces stored .zip members of an archive (RAR/7z) with
// the files they contain. Plain parents get pre-sliced segments; AES parents
// get a NestedSource into the decrypted stream, like ISO expansion. A zip that
// cannot be read or holds nothing streamable is kept as-is.
//
// extractNestedRars resolves RAR sets among the unzipped entries of all zips
// together, since old scene releases ship one RAR volume per zip. If it fails
// the volumes are kept as plain files.
func ExpandZipContents(ctx context.Context, contents []Content, poolManager pool.Manager, maxPrefetch int, readTimeout time.Duration, extractNestedRars func(context.Context, []Content) ([]Content, error)) []Content {
	out := make([]Content, 0, len(contents))
	var unzipped []Content
	for _, c := range contents {
		if c.IsDirectory || !IsZipName(c.Filename) || len(c.NestedSources) > 0 {
			out = append(out, c)
			continue
		}
		expanded, skipped, err := expandZipContent(ctx, c, poolManager, maxPrefetch, readTimeout)
		if err != nil || len(expanded) == 0 {
			slog.WarnContext(ctx, "Keeping zip file unexpanded", "file", c.Filename, "skipped_entries", skipped, "error", err)
			out = append(out, c)
			continue
		}
		if skipped > 0 {
			slog.WarnContext(ctx, "Skipped compressed or encrypted zip entries", "file", c.Filename, "skipped_entries", skipped)
		}
		unzipped = append(unzipped, expanded...)
	}
	if len(unzipped) == 0 {
		return out
	}
	extracted, err := extractNestedRars(ctx, unzipped)
	if err != nil {
		slog.WarnContext(ctx, "Failed to extract RAR set found inside zip files", "error", err)
		return append(out, unzipped...)
	}
	return append(out, extracted...)
}

func expandZipContent(ctx context.Context, c Content, poolManager pool.Manager, maxPrefetch int, readTimeout time.Duration) ([]Content, int, error) {
	rs, closer, err := iso.NewISOReadSeeker(ctx, iso.ISOSource{
		Filename: c.Filename, Segments: c.Segments, AesKey: c.AesKey, AesIV: c.AesIV, Size: c.Size,
	}, poolManager, maxPrefetch, readTimeout)
	if err != nil {
		return nil, 0, err
	}
	defer closer.Close()
	entries, skipped, err := ZipStoredEntries(ctx, &seekReaderAt{rs: rs}, c.Size)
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
			PackedSize:   e.Size,
			NzbdavID:     c.NzbdavID,
		}
		if len(c.AesKey) == 0 {
			segs, covered, err := SliceSegmentsForRange(c.Segments, e.Offset, e.Size)
			if err != nil {
				return nil, err
			}
			if covered != e.Size {
				return nil, errors.New("zip entry " + e.Name + " is not fully covered by segments")
			}
			nc.Segments = segs
		} else {
			// AES-CBC needs the IV chain from byte 0, so read through the full
			// parent and seek via InnerOffset.
			nc.NestedSources = []NestedSource{{
				Segments:        c.Segments,
				AesKey:          c.AesKey,
				AesIV:           c.AesIV,
				InnerOffset:     e.Offset,
				InnerLength:     e.Size,
				InnerVolumeSize: c.Size,
			}}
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
