package importer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"time"

	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/importer/archive"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	"github.com/kipsilabs/altmount/internal/importer/parser"
	"github.com/kipsilabs/altmount/internal/importer/parser/fileinfo"
	"github.com/kipsilabs/altmount/internal/importer/utils"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

var zipMagic = []byte("PK\x03\x04")

// isZipWrapper reports whether f should be unwrapped into its zip entries.
// Obfuscated names count only when they carry the zip magic and no known
// extension, so .epub/.cbz/.docx (zip containers themselves) stay intact.
func isZipWrapper(f parser.ParsedFile) bool {
	if f.IsRarArchive || f.Is7zArchive || f.IsPar2Archive || len(f.AesKey) > 0 || f.Encryption != metapb.Encryption_NONE {
		return false
	}
	if archive.IsZipName(f.Filename) {
		return true
	}
	return !utils.HasPopularExtension(f.Filename) && bytes.HasPrefix(f.FirstSegmentBytes, zipMagic)
}

// unwrapZips replaces zip wrappers in parsed.Files with their entries,
// so zip-wrapped RAR sets (old scene style) reach the regular archive pipeline.
func (proc *Processor) unwrapZips(ctx context.Context, parsed *parser.ParsedNzb) error {
	if !slices.ContainsFunc(parsed.Files, isZipWrapper) {
		return nil
	}
	readTimeout := time.Duration(proc.configGetter().Import.ReadTimeoutSeconds) * time.Second
	if readTimeout == 0 {
		readTimeout = 5 * time.Minute
	}
	// One filesystem per zip: obfuscated posts can give every zip the same name.
	cache := filesystem.NewImportSegmentCache(0)
	open := func(f parser.ParsedFile) (fs.File, error) {
		return filesystem.NewUsenetFileSystem(ctx, proc.poolManager, []parser.ParsedFile{f}, 1, nil, readTimeout, cache).Open(f.Filename)
	}
	files, err := unwrapZipFiles(ctx, open, parsed.Files, proc.configGetter().GetImportUnpackLimits())
	if err != nil {
		return err
	}
	if len(files) != len(parsed.Files) || !sameFiles(files, parsed.Files) {
		parsed.Files = files
		proc.parser.Reclassify(parsed)
	}
	return nil
}

func sameFiles(a, b []parser.ParsedFile) bool {
	for i := range a {
		if a[i].Filename != b[i].Filename {
			return false
		}
	}
	return true
}

type zipOpener func(f parser.ParsedFile) (fs.File, error)

// unwrapZipFiles expands every zip wrapper in files read through open. A zip
// that cannot be read or holds no usable entries is kept as-is, so imports are
// never worse off than without unwrapping.
func unwrapZipFiles(ctx context.Context, open zipOpener, files []parser.ParsedFile, limits config.UnpackLimits) ([]parser.ParsedFile, error) {
	out := make([]parser.ParsedFile, 0, len(files))
	for _, f := range files {
		if !isZipWrapper(f) {
			out = append(out, f)
			continue
		}
		entries, skipped, err := openZipEntries(ctx, open, f, limits)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || len(entries) == 0 {
			slog.WarnContext(ctx, "Keeping zip file unexpanded", "file", f.Filename, "skipped_entries", skipped, "error", err)
			out = append(out, f)
			continue
		}
		if skipped > 0 {
			slog.WarnContext(ctx, "Skipped unsupported zip entries", "file", f.Filename, "skipped_entries", skipped)
		}
		out = append(out, entries...)
	}
	return out, nil
}

func openZipEntries(ctx context.Context, open zipOpener, f parser.ParsedFile, limits config.UnpackLimits) ([]parser.ParsedFile, int, error) {
	file, err := open(f)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	ra, ok := file.(io.ReaderAt)
	if !ok {
		return nil, 0, fmt.Errorf("zip source does not support seeking")
	}
	entries, skipped, err := archive.ListZipEntries(ctx, ra, f.Size, limits)
	if err != nil {
		return nil, skipped, err
	}
	out := make([]parser.ParsedFile, 0, len(entries))
	for _, e := range entries {
		segs, covered, err := archive.SliceSegmentsForRange(f.Segments, e.Offset, e.PackedSize)
		if err != nil {
			return nil, skipped, err
		}
		if covered != e.PackedSize {
			return nil, skipped, fmt.Errorf("zip entry %q: segments cover %d of %d bytes", e.Name, covered, e.PackedSize)
		}
		// ponytail: entries are flattened to their base name; keep e.Name if
		// zips with folder structure turn up outside archives.
		name := path.Base(e.Name)
		out = append(out, parser.ParsedFile{
			Subject:          f.Subject,
			Filename:         name,
			OriginalFilename: name,
			Size:             e.Size,
			Compression:      e.Compression,
			Segments:         segs,
			Groups:           f.Groups,
			IsRarArchive:     fileinfo.IsRarFile(name),
			Is7zArchive:      fileinfo.Is7zFile(name),
			IsPar2Archive:    fileinfo.IsPar2File(name),
			Password:         f.Password,
			Salt:             f.Salt,
			ReleaseDate:      f.ReleaseDate,
			OriginalIndex:    f.OriginalIndex,
			NzbdavID:         f.NzbdavID,
		})
	}
	return out, skipped, nil
}
