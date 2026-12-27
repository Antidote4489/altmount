package archive

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	"github.com/kipsilabs/altmount/internal/importer/parser/fileinfo"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

// ParseInt safely converts string to int
func ParseInt(s string) int {
	num := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			num = num*10 + int(r-'0')
		} else {
			return -1
		}
	}
	return num
}

// HasExtension checks if a filename has an extension
func HasExtension(filename string) bool {
	return filepath.Ext(filename) != ""
}

var (
	// ErrNoAllowedFiles indicates that the archive contains no files matching allowed extensions
	ErrNoAllowedFiles = errors.New("archive contains no files with allowed extensions")
	// ErrNoFilesProcessed indicates that no files were successfully processed (all files failed validation)
	ErrNoFilesProcessed = errors.New("no files were successfully processed (all files failed validation)")
)

// NestedSource represents one inner archive volume's contribution to a nested file.
// Used when a file is inside an inner archive that is itself inside an outer archive.
type NestedSource struct {
	Segments        []*metapb.SegmentData // Outer archive segments covering this inner volume
	AesKey          []byte                // Outer AES key (empty if unencrypted)
	AesIV           []byte                // Outer AES IV
	InnerOffset     int64                 // Offset within decrypted inner volume where file data starts
	InnerLength     int64                 // Bytes of target file from this source
	InnerVolumeSize int64                 // Total decrypted size of inner volume (for AES cipher)
}

// Content represents a file within an archive for processing
type Content struct {
	InternalPath  string                `json:"internal_path"`
	Filename      string                `json:"filename"`
	Size          int64                 `json:"size"`                     // Uncompressed size (for file metadata)
	PackedSize    int64                 `json:"packed_size"`              // Compressed size in archive (for segment validation)
	Segments      []*metapb.SegmentData `json:"segments"`                 // Segment data for this file
	IsDirectory   bool                  `json:"is_directory,omitempty"`   // Indicates if this is a directory
	AesKey        []byte                `json:"aes_key,omitempty"`        // AES encryption key (if encrypted)
	AesIV         []byte                `json:"aes_iv,omitempty"`         // AES initialization vector (if encrypted)
	NzbdavID      string                `json:"nzbdav_id,omitempty"`      // Original ID from nzbdav
	NestedSources []NestedSource        `json:"nested_sources,omitempty"` // Nested archive sources (encrypted outer)
	// ISOExpansionIndex is non-zero for files expanded from an ISO archive.
	// It is the 1-based position of this file when all ISO files in the archive
	// are sorted by size descending (1 = largest / main feature).
	// Zero means this Content did not come from an ISO.
	ISOExpansionIndex int `json:"iso_expansion_index,omitempty"`
	// ClipBoundaries is the per-clip timeline table for a byte-concatenated
	// multi-clip Blu-ray main feature. Empty for everything else. At read
	// time a TS filter adds each clip's Delta90k to the timestamps inside
	// its byte range to build one continuous timeline.
	ClipBoundaries []ClipBoundary `json:"clip_boundaries,omitempty"`
	// Compression is set for small compressed members that are unpacked on open.
	// Segments / NestedSources then cover the PackedSize packed bytes.
	Compression *metapb.Compression `json:"-"`
	// PartialRelease is set if damaged files of the release were left out.
	PartialRelease bool `json:"-"`
	// Err is set on an archive that could not be unpacked and must fail the import.
	Err error `json:"-"`
	// FirstSegmentBytes holds the warm yEnc-decoded bytes of the first segment
	// captured during NZB parsing, allowing instant header analysis without wire calls.
	FirstSegmentBytes []byte `json:"-"`
}

// ClipBoundary mirrors metapb.ClipBoundary at the archive layer: one clip in a
// concatenated multi-clip BD main feature. ByteLen is the clip's size in the
// virtual file; Delta90k is the signed 90 kHz timeline offset for packets
// inside this clip's byte range.
type ClipBoundary struct {
	ByteLen  int64 `json:"byte_len"`
	Delta90k int64 `json:"delta_90k"`
}

// maxCompressedVideo is lower than the limit for other files, as playback would
// have to wait for the whole video to be unpacked.
const maxCompressedVideo = 100 << 20

// UnpackLimits says in an error which compressed files are supported.
var UnpackLimits = fmt.Sprintf("only unencrypted, non-solid files up to %d MB (videos: %d MB) are unpacked",
	compressed.MaxFileSize>>20, maxCompressedVideo>>20)

// CanUnpackOnOpen reports whether a compressed archive member may be unpacked
// when it is opened. Files the importer has to look into itself (archives, disc
// images, PAR2) need random access and stay unsupported.
func CanUnpackOnOpen(name string, packedSize, size int64) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".iso", ".par2", ".zip":
		return false
	}
	limit := int64(compressed.MaxFileSize)
	if fileinfo.IsVideoFile(name) {
		limit = maxCompressedVideo
	}
	return packedSize > 0 && packedSize <= limit && size > 0 && size <= limit &&
		!fileinfo.IsRarFile(name) && !fileinfo.Is7zFile(name)
}

// IsStreamableOrMediaFile reports whether a file is the payload of a release (media,
// disc image or a further archive) rather than a sidecar that can be left out.
func IsStreamableOrMediaFile(filename string) bool {
	if fileinfo.IsVideoFile(filename) || fileinfo.IsRarFile(filename) || fileinfo.Is7zFile(filename) {
		return true
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".iso", ".flac", ".mp3", ".m4a", ".aac", ".wav", ".ogg", ".opus", ".m4b":
		return true
	}
	return false
}

// ClaimPath returns path, or path with a _1, _2, … suffix if another member of the
// same import already has it (sibling zips often hold equally named files).
func ClaimPath(claimed map[string]struct{}, path string) string {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for i := 1; ; i++ {
		if _, taken := claimed[path]; !taken {
			claimed[path] = struct{}{}
			return path
		}
		path = fmt.Sprintf("%s_%d%s", stem, i, ext)
	}
}

// GetContentSegments returns all segments for a Content,
// collecting from NestedSources for encrypted nested archive content.
func GetContentSegments(content Content) []*metapb.SegmentData {
	if len(content.NestedSources) > 0 {
		var all []*metapb.SegmentData
		for _, ns := range content.NestedSources {
			all = append(all, ns.Segments...)
		}
		return all
	}
	return content.Segments
}

// ValidateSegmentIntegrity checks if the segments provided for a file actually cover the expected size.
// Returns an error if segment coverage is significantly lower than expected (1% shortfall threshold).
func ValidateSegmentIntegrity(ctx context.Context, content Content) error {
	const shortfallThresholdPercent = 1 // Fail if more than 1% of the file is missing

	if len(content.NestedSources) > 0 {
		// For nested sources, validate each source independently
		for _, ns := range content.NestedSources {
			var covered int64
			for _, seg := range ns.Segments {
				covered += (seg.EndOffset - seg.StartOffset + 1)
			}

			shortfall := ns.InnerLength - covered
			if shortfall > 0 {
				shortfallPercent := (shortfall * 100) / ns.InnerLength
				if shortfallPercent >= shortfallThresholdPercent {
					return fmt.Errorf("corrupted nested source: missing %d bytes (%d%% of part)", shortfall, shortfallPercent)
				}
			}
		}
	} else {
		// For standard files, validate total segment coverage against PackedSize (if available).
		// PackedSize (not Size) is correct here because segments carry the archive's *packed*
		// bytes: for a compressed archive (e.g. 7z) the packed stream is smaller than the
		// declared unpacked Size, so comparing against Size would raise a false shortfall.
		// The stored-archive case where PackedSize is itself unreliable (truncated volume
		// following collapses it to match the partial segments) is caught by the RAR-specific
		// coverage guard in the rar package, which knows which files are compressed.
		var totalCovered int64
		for _, seg := range content.Segments {
			totalCovered += (seg.EndOffset - seg.StartOffset + 1)
		}

		expectedSize := content.PackedSize
		if expectedSize <= 0 {
			expectedSize = content.Size
		}

		if expectedSize > 0 {
			shortfall := expectedSize - totalCovered
			if shortfall > 0 {
				shortfallPercent := (shortfall * 100) / expectedSize
				if shortfallPercent >= shortfallThresholdPercent {
					return fmt.Errorf("corrupted file: missing %d bytes (%d%% of total size)", shortfall, shortfallPercent)
				}
			}
		}
	}

	return nil
}

// SliceSegmentsForRange returns the slice of segment ranges covering [offset, offset+size-1]
// This is similar to slicePartSegments in rar_processor.go
func SliceSegmentsForRange(segments []*metapb.SegmentData, offset int64, size int64) ([]*metapb.SegmentData, int64, error) {
	if size <= 0 {
		return nil, 0, nil
	}
	if offset < 0 {
		return nil, 0, errors.New("negative offset")
	}

	targetStart := offset
	targetEnd := offset + size - 1
	var covered int64
	out := []*metapb.SegmentData{}

	// cumulative absolute position across all segments
	var absPos int64
	for _, seg := range segments {
		segSize := (seg.EndOffset - seg.StartOffset + 1)
		if segSize <= 0 {
			continue
		}
		segAbsStart := absPos
		segAbsEnd := absPos + segSize - 1

		// If segment ends before target range starts, skip
		if segAbsEnd < targetStart {
			absPos += segSize
			continue
		}
		// If segment starts after target range ends, we can stop
		if segAbsStart > targetEnd {
			break
		}

		// Calculate overlap
		overlapStart := max(segAbsStart, targetStart)
		overlapEnd := min(segAbsEnd, targetEnd)

		if overlapEnd >= overlapStart {
			// Translate back to segment-relative offsets
			relStart := seg.StartOffset + (overlapStart - segAbsStart)
			relEnd := seg.StartOffset + (overlapEnd - segAbsStart)

			if relStart < seg.StartOffset {
				relStart = seg.StartOffset
			}
			if relEnd > seg.EndOffset {
				relEnd = seg.EndOffset
			}

			out = append(out, &metapb.SegmentData{
				Id:          seg.Id,
				StartOffset: relStart,
				EndOffset:   relEnd,
				SegmentSize: seg.SegmentSize,
			})
			covered += (relEnd - relStart + 1)

			if overlapEnd == targetEnd {
				break
			}
		}
		absPos += segSize
	}

	return out, covered, nil
}

// EncryptedSources lists the encrypted byte ranges that make up c, or nil when
// c is backed by plain segments.
func EncryptedSources(c Content) []NestedSource {
	if len(c.NestedSources) > 0 {
		return c.NestedSources
	}
	if len(c.AesKey) == 0 {
		return nil
	}
	return []NestedSource{{
		Segments:        c.Segments,
		AesKey:          c.AesKey,
		AesIV:           c.AesIV,
		InnerLength:     c.Size,
		InnerVolumeSize: c.Size,
	}}
}

// SliceNestedSources returns the part of sources covering [offset, offset+size).
// Segments stay whole because AES-CBC streams are read from their own start.
func SliceNestedSources(sources []NestedSource, offset, size int64) ([]NestedSource, error) {
	if offset < 0 || size < 0 {
		return nil, errors.New("negative nested range")
	}
	var out []NestedSource
	for _, s := range sources {
		if size == 0 {
			break
		}
		if offset >= s.InnerLength {
			offset -= s.InnerLength
			continue
		}
		n := min(s.InnerLength-offset, size)
		s.InnerOffset += offset
		s.InnerLength = n
		out = append(out, s)
		offset = 0
		size -= n
	}
	if size > 0 {
		return nil, fmt.Errorf("nested range exceeds its sources by %d bytes", size)
	}
	return out, nil
}

// DecryptingEntry describes how to read c at import time.
func DecryptingEntry(c Content) filesystem.DecryptingFileEntry {
	entry := filesystem.DecryptingFileEntry{Filename: c.Filename, DecryptedSize: c.Size}
	sources := EncryptedSources(c)
	if len(sources) == 0 {
		entry.Segments = c.Segments
		entry.FirstSegmentBytes = c.FirstSegmentBytes
		return entry
	}
	for _, s := range sources {
		entry.Parts = append(entry.Parts, filesystem.DecryptingFileEntry{
			Filename:      c.Filename,
			Segments:      s.Segments,
			DecryptedSize: s.InnerLength,
			AesKey:        s.AesKey,
			AesIV:         s.AesIV,
			ParentOffset:  s.InnerOffset,
			ParentSize:    s.InnerVolumeSize,
		})
	}
	return entry
}
