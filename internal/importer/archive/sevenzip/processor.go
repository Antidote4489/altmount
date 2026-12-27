package sevenzip

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/javi11/sevenzip"
	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/errors"
	"github.com/kipsilabs/altmount/internal/importer/archive"
	"github.com/kipsilabs/altmount/internal/importer/archive/rar"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	"github.com/kipsilabs/altmount/internal/importer/parser"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/pool"
	"github.com/kipsilabs/altmount/internal/progress"
	"github.com/kipsilabs/altmount/internal/usenet"
	"golang.org/x/text/encoding/unicode"
)

// sevenZipProcessor handles 7zip archive analysis and content extraction
type sevenZipProcessor struct {
	log          *slog.Logger
	poolManager  pool.Manager
	configGetter config.ConfigGetter
	// segmentStore resolves the streaming segment store, whose warmed head and
	// tail articles the header pass reads through; nil when caching is off.
	segmentStore func() usenet.SegmentStore
}

// SetSegmentStore lets analysis passes read articles the import warm-up already
// fetched instead of paying a second provider round trip for them.
func (sz *sevenZipProcessor) SetSegmentStore(resolve func() usenet.SegmentStore) {
	sz.segmentStore = resolve
}

// newSegmentCache is the import-scoped cache for one analysis pass, reading
// through to the streaming store when one is wired.
func (sz *sevenZipProcessor) newSegmentCache() *filesystem.ImportSegmentCache {
	c := filesystem.NewImportSegmentCache(0)
	if sz.segmentStore != nil {
		if store := sz.segmentStore(); store != nil {
			c.WithFallback(store)
		}
	}
	return c
}

// NewProcessor creates a new 7zip processor
func NewProcessor(poolManager pool.Manager, configGetter config.ConfigGetter) Processor {
	return &sevenZipProcessor{
		log:          slog.Default().With("component", "7z-processor"),
		poolManager:  poolManager,
		configGetter: configGetter,
	}
}

// Pre-compiled regex patterns for 7zip file detection and sorting
var (
	// Pattern for multi-part 7zip: filename.7z.001, filename.7z.002
	sevenZipPartPattern = regexp.MustCompile(`^(.+)\.7z\.(\d+)$`)
	// Pattern for extracting just the number from .7z.001
	sevenZipPartNumberPattern = regexp.MustCompile(`\.7z\.(\d+)$`)
)

// CreateFileMetadataFromSevenZipContent creates FileMetadata from SevenZipContent for the metadata system.
// Delegates to archive.NewFileMetadataFromContent so the mapping stays shared with
// non-7z callers (e.g. ISO expansion).
func (sz *sevenZipProcessor) CreateFileMetadataFromSevenZipContent(
	content Content,
	sourceNzbPath string,
	releaseDate int64,
	nzbdavId string,
) *metapb.FileMetadata {
	return archive.NewFileMetadataFromContent(content, sourceNzbPath, releaseDate, nzbdavId)
}

// deriveAESKey derives the AES encryption key from a password using the 7-zip algorithm
func (sz *sevenZipProcessor) deriveAESKey(password string, fileInfo sevenzip.FileInfo) ([]byte, error) {
	// Encode password as UTF-16LE (per 7zip AES-256 KDF spec)
	utf16le := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
	pwBytes, err := utf16le.NewEncoder().Bytes([]byte(password))
	if err != nil {
		return nil, fmt.Errorf("failed to encode password: %w", err)
	}

	salt := fileInfo.AESSalt
	key := make([]byte, sha256.Size)

	if fileInfo.KDFIterations == 0 {
		// Special case: no hashing, copy (password || salt) padded to 32 bytes
		copy(key, pwBytes)
		if len(pwBytes) < len(key) {
			copy(key[len(pwBytes):], salt)
		}
	} else {
		// 7zip KDF: each round feeds password_utf16le || salt || uint64_le(i) to SHA-256
		h := sha256.New()
		var counter [8]byte
		for i := uint64(0); i < uint64(fileInfo.KDFIterations); i++ {
			h.Write(pwBytes)
			h.Write(salt)
			binary.LittleEndian.PutUint64(counter[:], i)
			h.Write(counter[:])
		}
		copy(key, h.Sum(nil))
	}

	return key, nil
}

// AnalyzeSevenZipContentFromNzb analyzes a 7zip archive directly from NZB data without downloading
// This implementation uses sevenzip with UsenetFileSystem to analyze 7z structure and stream data from Usenet
// Returns an array of files to be added to the metadata with all the info and segments for each file
func (sz *sevenZipProcessor) AnalyzeSevenZipContentFromNzb(ctx context.Context, sevenZipFiles []parser.ParsedFile, password string, progressTracker *progress.Tracker) ([]Content, error) {
	if sz.poolManager == nil {
		return nil, errors.NewNonRetryableError("no pool manager available", nil)
	}

	cfg := sz.configGetter()
	readTimeout := time.Duration(cfg.Import.ReadTimeoutSeconds) * time.Second
	if readTimeout == 0 {
		readTimeout = 5 * time.Minute
	}
	allowNestedRarExtraction := true
	if cfg.Import.AllowNestedRarExtraction != nil {
		allowNestedRarExtraction = *cfg.Import.AllowNestedRarExtraction
	}

	// Rename 7zip files to match the first file's base name and sort
	sortedFiles := renameSevenZipFilesAndSort(sevenZipFiles)

	// Create Usenet filesystem for 7zip access - this enables sevenzip to access
	// 7zip part files directly from Usenet without downloading. Header analysis only
	// reads initial volume headers, so prefetch is capped at 1.
	headerAnalysisPrefetch := 1
	// Import-scoped segment cache: sevenzip.OpenReader drives the filesystem
	// purely through ReadAt, which builds a brand-new UsenetReader per call
	// (see UsenetFile.ReadAt) — without a shared cache, every central-directory
	// or header probe that revisits an already-fetched segment re-downloads it.
	// Bounded and released (by dropping the reference) when this pass returns.
	segStore := sz.newSegmentCache()
	defer segStore.LogStats(ctx, sz.log, "7z-header")
	ufs := filesystem.NewUsenetFileSystem(ctx, sz.poolManager, sortedFiles, headerAnalysisPrefetch, progressTracker, readTimeout, segStore)

	// Extract filenames for first part detection
	fileNames := make([]string, len(sortedFiles))
	for i, file := range sortedFiles {
		fileNames[i] = file.Filename
	}

	// Find the first 7zip part using intelligent detection
	mainSevenZipFile, err := sz.getFirstSevenZipPart(fileNames)
	if err != nil {
		return nil, err
	}

	sz.log.InfoContext(ctx, "Starting 7zip analysis",
		"main_file", mainSevenZipFile,
		"total_parts", len(sortedFiles),
		"7z_files", len(sevenZipFiles),
		"has_password", password != "")

	// Create Afero adapter for the Usenet filesystem
	aferoFS := filesystem.NewAferoAdapter(ufs)

	// Check context before expensive archive open operation
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Open 7zip archive using OpenReaderWithPassword if password provided
	var reader *sevenzip.ReadCloser
	if password != "" {
		reader, err = sevenzip.OpenReaderWithPassword(mainSevenZipFile, password, aferoFS)
		if err != nil {
			return nil, errors.NewNonRetryableError(fmt.Sprintf("failed to open password-protected 7zip archive %q", mainSevenZipFile), err)
		}
		sz.log.DebugContext(ctx, "Using password to unlock 7zip archive", "archive", mainSevenZipFile)
	} else {
		reader, err = sevenzip.OpenReader(mainSevenZipFile, aferoFS)
		if err != nil {
			return nil, errors.NewNonRetryableError(fmt.Sprintf("failed to open 7zip archive %q", mainSevenZipFile), err)
		}
	}
	defer reader.Close()

	// List files with their offsets
	fileInfos, err := reader.ListFilesWithOffsets()
	if err != nil {
		return nil, errors.NewNonRetryableError(fmt.Sprintf("failed to list files in 7zip archive %q", mainSevenZipFile), err)
	}

	if len(fileInfos) == 0 {
		return nil, errors.NewNonRetryableError("no valid files found in 7zip archive. Compressed or encrypted archives are not supported", nil)
	}

	sz.log.DebugContext(ctx, "Successfully analyzed 7zip archive",
		"main_file", mainSevenZipFile,
		"files_found", len(fileInfos))

	// Check context before conversion phase
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Convert sevenzip FileInfo results to Content
	// Note: AES credentials are extracted per-file, not per-archive
	contents, err := sz.convertFileInfosToSevenZipContent(fileInfos, sevenZipFiles, password)
	if err != nil {
		return nil, errors.NewNonRetryableError("failed to convert 7zip results to content", err)
	}

	// Verify we have valid files after filtering
	if len(contents) == 0 {
		return nil, errors.NewNonRetryableError("no valid files found in 7zip archive after filtering. Only uncompressed files are supported", nil)
	}

	// Check for nested RAR archives and process them
	if allowNestedRarExtraction {
		contents, err = rar.UnpackNested(ctx, sz.poolManager, sz.configGetter, sz.segmentStore, contents)
		if err != nil {
			return nil, errors.NewNonRetryableError("failed to process nested RAR archives", err)
		}
	}

	return contents, nil
}

// getFirstSevenZipPart finds and returns the filename of the first part of a 7zip archive
// This method prioritizes .7z files over .7z.001 files
func (sz *sevenZipProcessor) getFirstSevenZipPart(sevenZipFileNames []string) (string, error) {
	if len(sevenZipFileNames) == 0 {
		return "", errors.NewNonRetryableError("no 7zip files provided", nil)
	}

	// If only one file, return it
	if len(sevenZipFileNames) == 1 {
		return sevenZipFileNames[0], nil
	}

	// Group files by base name and find first parts
	type candidateFile struct {
		filename string
		baseName string
		partNum  int
		priority int // Lower number = higher priority
	}

	var candidates []candidateFile

	for _, filename := range sevenZipFileNames {
		base, part := sz.parseSevenZipFilename(filename)

		// Only consider files that are actually first parts (part 0)
		if part != 0 {
			continue
		}

		// Determine priority based on file extension pattern
		priority := sz.getSevenZipFilePriority(filename)

		candidates = append(candidates, candidateFile{
			filename: filename,
			baseName: base,
			partNum:  part,
			priority: priority,
		})
	}

	if len(candidates) == 0 {
		return "", errors.NewNonRetryableError("no valid first 7zip part found in archive", nil)
	}

	// Sort by priority (lower number = higher priority), then by filename for consistency
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.priority < best.priority ||
			(candidate.priority == best.priority && candidate.filename < best.filename) {
			best = candidate
		}
	}

	sz.log.DebugContext(context.Background(), "Selected first 7zip part",
		"filename", best.filename,
		"base_name", best.baseName,
		"priority", best.priority,
		"total_candidates", len(candidates))

	return best.filename, nil
}

// getSevenZipFilePriority returns the priority for different 7zip file types
// Lower number = higher priority
func (sz *sevenZipProcessor) getSevenZipFilePriority(filename string) int {
	lowerName := strings.ToLower(filename)

	// Priority 1: .7z files (main archive)
	if strings.HasSuffix(lowerName, ".7z") && !strings.Contains(lowerName, ".7z.") {
		return 1
	}

	// Priority 2: .7z.001 patterns (first part of multi-part)
	if strings.Contains(lowerName, ".7z.") {
		return 2
	}

	// Priority 3: Everything else
	return 3
}

// parseSevenZipFilename extracts base name and part number from 7zip filename
func (sz *sevenZipProcessor) parseSevenZipFilename(filename string) (base string, part int) {
	lowerFilename := strings.ToLower(filename)

	// Pattern 1: filename.7z.001, filename.7z.002 (multi-part)
	if matches := sevenZipPartPattern.FindStringSubmatch(filename); len(matches) > 2 {
		base = matches[1]
		if partNum := archive.ParseInt(matches[2]); partNum >= 0 {
			// Convert 1-based part numbers to 0-based (001 becomes 0, 002 becomes 1)
			if partNum > 0 {
				part = partNum - 1
			}
			return base, part
		}
	}

	// Pattern 2: filename.7z (single archive)
	if strings.HasSuffix(lowerFilename, ".7z") {
		base = strings.TrimSuffix(filename, filepath.Ext(filename))
		return base, 0 // First part
	}

	// Unknown pattern - return filename as base with high part number (sorts last)
	return filename, 999999
}

// convertFileInfosToSevenZipContent converts sevenzip FileInfo results to Content
// Note: AES credentials are extracted per-file from each file's encryption metadata
func (sz *sevenZipProcessor) convertFileInfosToSevenZipContent(fileInfos []sevenzip.FileInfo, sevenZipFiles []parser.ParsedFile, password string) ([]Content, error) {
	out := make([]Content, 0, len(fileInfos))

	for _, fi := range fileInfos {
		// Skip directories (7zip lists directories as files with trailing slash)
		isDirectory := strings.HasSuffix(fi.Name, "/") || fi.Size == 0
		if isDirectory {
			sz.log.DebugContext(context.Background(), "Skipping directory in 7zip archive", "path", fi.Name)
			continue
		}

		// Skip compressed files - they cannot be directly streamed
		if fi.Compressed {
			sz.log.WarnContext(context.Background(), "Skipping compressed file in 7zip archive (compression not supported)", "path", fi.Name)
			continue
		}

		// Normalize backslashes in path (Windows-style paths in 7zip archives)
		normalizedName := strings.ReplaceAll(fi.Name, "\\", "/")

		// Extract AES credentials from this file's encryption metadata (if encrypted)
		// Each file can have its own encryption credentials
		var aesKey, aesIV []byte
		if password != "" && fi.Encrypted && len(fi.AESIV) > 0 {
			aesIV = fi.AESIV
			// Derive the AES key from the password using the 7-zip algorithm
			derivedKey, err := sz.deriveAESKey(password, fi)
			if err != nil {
				sz.log.WarnContext(context.Background(), "Failed to derive AES key for file",
					"file", normalizedName,
					"error", err)
				continue
			}
			aesKey = derivedKey
		}

		// Extract ID from the first part of the archive
		var nzbdavID string
		if len(sevenZipFiles) > 0 {
			nzbdavID = sevenZipFiles[0].NzbdavID
		}

		content := Content{
			InternalPath: normalizedName,
			Filename:     filepath.Base(normalizedName),
			Size:         int64(fi.Size),
			IsDirectory:  isDirectory,
			AesKey:       aesKey,
			AesIV:        aesIV,
			NzbdavID:     nzbdavID,
		}

		// Map the file's offset and size to segments from the 7z parts
		segments, err := sz.mapOffsetToSegments(fi, sevenZipFiles)
		if err != nil {
			sz.log.WarnContext(context.Background(), "Failed to map segments for file", "error", err, "file", fi.Name)
			continue
		}

		content.Segments = segments
		out = append(out, content)
	}

	return out, nil
}

// mapOffsetToSegments maps a file's offset within the 7z archive to Usenet segments
func (sz *sevenZipProcessor) mapOffsetToSegments(
	fi sevenzip.FileInfo,
	sevenZipFiles []parser.ParsedFile,
) ([]*metapb.SegmentData, error) {
	// The FileInfo provides:
	// - Offset: where the file data starts in the archive
	// - Size: the size of the file data
	// - FolderIndex: which folder/stream contains this data

	// For multi-part archives, we need to figure out which part contains the data
	// For now, we'll assume single-part or that the data is contiguous
	// This is a simplified implementation - a full implementation would need to handle
	// data spanning multiple archive parts

	var allSegments []*metapb.SegmentData
	var totalSize int64

	// Collect all segments from all 7z parts in order
	for _, szFile := range sevenZipFiles {
		for _, seg := range szFile.Segments {
			allSegments = append(allSegments, seg)
			totalSize += (seg.EndOffset - seg.StartOffset + 1)
		}
	}

	// Now slice the segments to cover [offset, offset + size]
	offset := int64(fi.Offset)
	size := int64(fi.Size)

	// For AES-encrypted files, the data in the archive is padded to 16-byte blocks.
	// We need to include the padding bytes in our segment mapping so the AES decrypt
	// reader can read the complete encrypted data.
	if fi.Encrypted && len(fi.AESIV) > 0 {
		const aesBlockSize = 16
		if size%aesBlockSize != 0 {
			size = size + (aesBlockSize - (size % aesBlockSize))
		}
	}

	slicedSegments, covered, err := archive.SliceSegmentsForRange(allSegments, offset, size)
	if err != nil {
		return nil, fmt.Errorf("failed to slice segments: %w", err)
	}

	if covered != size {
		sz.log.WarnContext(context.Background(), "Segment coverage mismatch",
			"file", fi.Name,
			"expected", size,
			"covered", covered,
			"offset", offset)
	}

	return slicedSegments, nil
}

// extractBaseFilename extracts the base filename without the part suffix
func extractBaseFilenameSevenZip(filename string) string {
	// Try the part pattern
	if matches := sevenZipPartPattern.FindStringSubmatch(filename); len(matches) > 1 {
		return matches[1]
	}

	// If no pattern matches, return the filename without extension
	return strings.TrimSuffix(filename, filepath.Ext(filename))
}

// renameSevenZipFilesAndSort renames all 7z files to have the same base name and sorts them
func renameSevenZipFilesAndSort(sevenZipFiles []parser.ParsedFile) []parser.ParsedFile {
	// Check if any files have no extension or if there are duplicate filenames - if so, we'll treat it as allFilesNoExt and add extensions
	allFilesNoExt := false
	seenNames := make(map[string]struct{})
	for _, file := range sevenZipFiles {
		if !archive.HasExtension(file.Filename) {
			allFilesNoExt = true
			break
		}
		if _, exists := seenNames[file.Filename]; exists {
			allFilesNoExt = true
			break
		}
		seenNames[file.Filename] = struct{}{}
	}

	// Get base filename from first file if all files have no extension
	baseFilename := ""
	if allFilesNoExt {
		// Sort files alphabetically to ensure consistent base filename selection
		sort.Slice(sevenZipFiles, func(i, j int) bool {
			return sevenZipFiles[i].Filename < sevenZipFiles[j].Filename
		})
		// Use the first file's name as the base for all parts (stripping any added extension)
		if len(sevenZipFiles) > 0 {
			baseFilename = sevenZipFiles[0].Filename
			if ext := filepath.Ext(baseFilename); ext != "" {
				baseFilename = strings.TrimSuffix(baseFilename, ext)
			}
		}
	} else {
		// Sort files by part number BEFORE extracting base filename
		// This ensures we use the correct first part's base name
		sort.Slice(sevenZipFiles, func(i, j int) bool {
			partI := extractSevenZipPartNumber(sevenZipFiles[i].Filename)
			partJ := extractSevenZipPartNumber(sevenZipFiles[j].Filename)
			return partI < partJ
		})

		// Get the base name of the first 7zip file (for existing extension handling)
		firstFileBase := extractBaseFilenameSevenZip(sevenZipFiles[0].Filename)

		// Rename all files to match the base name of the first file while preserving original part naming
		for i := range sevenZipFiles {
			originalFileName := sevenZipFiles[i].Filename

			// Try to extract the part suffix from the original filename
			partSuffix := getPartSuffixSevenZip(originalFileName)

			// Construct new filename with first file's base name and original part suffix
			sevenZipFiles[i].Filename = firstFileBase + partSuffix
		}
	}

	// Apply normalization with unified base filename support
	normalizedFiles := make([]parser.ParsedFile, len(sevenZipFiles))
	for i, file := range sevenZipFiles {
		normalizedFiles[i] = file
		// Use OriginalIndex to preserve part numbering from original NZB order
		// Pass total file count for zero-padding and base filename for unified naming
		normalizedFiles[i].Filename = normalize7zPartFilename(file.Filename, file.OriginalIndex, allFilesNoExt, len(sevenZipFiles), baseFilename)
	}

	// Sort files by part number
	sort.Slice(normalizedFiles, func(i, j int) bool {
		partI := extractSevenZipPartNumber(normalizedFiles[i].Filename)
		partJ := extractSevenZipPartNumber(normalizedFiles[j].Filename)
		return partI < partJ
	})

	return normalizedFiles
}

// getPartSuffixSevenZip returns the canonical .7z.NNN suffix for a 7zip volume filename.
// Handles two multi-volume naming conventions:
//   - New format (.7z.001, .7z.002, …): preserved as-is
//   - Old format (.7z for vol 1, .002/.016/… for subsequent vols): converted to .7z.NNN
func getPartSuffixSevenZip(originalFileName string) string {
	// Already in new format: .7z.NNN — preserve as-is
	if matches := sevenZipPartNumberPattern.FindStringSubmatch(originalFileName); len(matches) > 1 {
		return fmt.Sprintf(".7z.%s", matches[1])
	}

	lower := strings.ToLower(originalFileName)

	// Old format first volume: name.7z → becomes name.7z.001
	if strings.HasSuffix(lower, ".7z") {
		return ".7z.001"
	}

	// Old format subsequent volumes: name.002, name.016 → become name.7z.002, name.7z.016
	if matches := numericPatternNumber.FindStringSubmatch(originalFileName); len(matches) > 1 {
		return fmt.Sprintf(".7z.%s", matches[1])
	}

	return filepath.Ext(originalFileName)
}

// extractSevenZipPartNumber extracts numeric part from 7z extension for sorting.
// Handles two multi-volume conventions:
//   - New format: name.7z.001, name.7z.002, ...  (sevenZipPartNumberPattern)
//   - Old format: name.7z (vol 1), name.001 (vol 2), name.002 (vol 3), ...
func extractSevenZipPartNumber(fileName string) int {
	// New format: .7z.NNN
	if matches := sevenZipPartNumberPattern.FindStringSubmatch(fileName); len(matches) > 1 {
		if partNum := archive.ParseInt(matches[1]); partNum > 0 {
			return partNum
		}
	}

	// Old format first volume: .7z (no part number) → sort before all numbered parts
	if strings.HasSuffix(strings.ToLower(fileName), ".7z") {
		return 0
	}

	// Old format subsequent volumes: plain numeric extension (.001, .002, .016, ...)
	// These follow the .7z volume so they get part numbers starting at 1.
	if matches := numericPatternNumber.FindStringSubmatch(fileName); len(matches) > 1 {
		if partNum := archive.ParseInt(matches[1]); partNum >= 0 {
			return partNum
		}
	}

	return 999999 // Unknown format goes last
}

// ExtractNestedRars delegates to the RAR processor: once mapped, the volumes no
// longer depend on the parent archive's format.
func (sz *sevenZipProcessor) ExtractNestedRars(ctx context.Context, contents []Content) (extracted, rest []Content) {
	return rar.NewProcessor(sz.poolManager, sz.configGetter).ExtractNestedRars(ctx, contents)
}
