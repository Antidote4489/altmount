package importer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"time"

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

// unwrapZips replaces zip wrappers in parsed.Files with their stored entries,
// so zip-wrapped RAR sets (old scene style) reach the regular archive pipeline.
func (proc *Processor) unwrapZips(ctx context.Context, parsed *parser.ParsedNzb) error {
	var zips []parser.ParsedFile
	for _, f := range parsed.Files {
		if isZipWrapper(f) {
			zips = append(zips, f)
		}
	}
	if len(zips) == 0 {
		return nil
	}
	readTimeout := time.Duration(proc.configGetter().Import.ReadTimeoutSeconds) * time.Second
	if readTimeout == 0 {
		readTimeout = 5 * time.Minute
	}
	ufs := filesystem.NewUsenetFileSystem(ctx, proc.poolManager, zips, 1, nil, readTimeout, filesystem.NewImportSegmentCache(0))
	files, err := unwrapZipFiles(ctx, ufs, parsed.Files)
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

// unwrapZipFiles expands every zip wrapper in files read through fsys. A zip
// that cannot be read or holds no stored entries is kept as-is, so imports are
// never worse off than without unwrapping.
func unwrapZipFiles(ctx context.Context, fsys fs.FS, files []parser.ParsedFile) ([]parser.ParsedFile, error) {
	out := make([]parser.ParsedFile, 0, len(files))
	for _, f := range files {
		if !isZipWrapper(f) {
			out = append(out, f)
			continue
		}
		entries, skipped, err := openZipEntries(ctx, fsys, f)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || len(entries) == 0 {
			slog.WarnContext(ctx, "Keeping zip file unexpanded", "file", f.Filename, "skipped_entries", skipped, "error", err)
			out = append(out, f)
			continue
		}
		if skipped > 0 {
			slog.WarnContext(ctx, "Skipped compressed or encrypted zip entries", "file", f.Filename, "skipped_entries", skipped)
		}
		out = append(out, entries...)
	}
	return out, nil
}

func openZipEntries(ctx context.Context, fsys fs.FS, f parser.ParsedFile) ([]parser.ParsedFile, int, error) {
	file, err := fsys.Open(f.Filename)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	ra, ok := file.(io.ReaderAt)
	if !ok {
		return nil, 0, fmt.Errorf("zip source does not support seeking")
	}
	entries, skipped, err := archive.ZipStoredEntries(ctx, ra, f.Size)
	if err != nil {
		return nil, skipped, err
	}
	out := make([]parser.ParsedFile, 0, len(entries))
	for _, e := range entries {
		segs, covered, err := archive.SliceSegmentsForRange(f.Segments, e.Offset, e.Size)
		if err != nil {
			return nil, skipped, err
		}
		if covered != e.Size {
			return nil, skipped, fmt.Errorf("zip entry %q: segments cover %d of %d bytes", e.Name, covered, e.Size)
		}
		// ponytail: entries are flattened to their base name; keep e.Name if
		// zips with folder structure turn up outside archives.
		name := path.Base(e.Name)
		out = append(out, parser.ParsedFile{
			Subject:          f.Subject,
			Filename:         name,
			OriginalFilename: name,
			Size:             e.Size,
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
