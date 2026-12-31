package rar

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/javi11/rardecode/v2"
	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/errors"
	"github.com/kipsilabs/altmount/internal/importer/archive"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	"github.com/kipsilabs/altmount/internal/importer/parser"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/pool"
	"github.com/kipsilabs/altmount/internal/progress"
	"github.com/kipsilabs/altmount/internal/usenet"
	concpool "github.com/sourcegraph/conc/pool"
)

// rarProcessor handles RAR archive analysis and content extraction
type rarProcessor struct {
	log          *slog.Logger
	poolManager  pool.Manager
	configGetter config.ConfigGetter
	// segmentStore resolves the streaming segment store, whose warmed first
	// articles the header pass reads through; nil when caching is off.
	segmentStore func() usenet.SegmentStore
}

// SetSegmentStore lets analysis passes read articles the import warm-up already
// fetched instead of paying a second provider round trip for them.
func (rh *rarProcessor) SetSegmentStore(resolve func() usenet.SegmentStore) {
	rh.segmentStore = resolve
}

// newSegmentCache is the import-scoped cache for one analysis pass, reading
// through to the streaming store when one is wired.
func (rh *rarProcessor) newSegmentCache() *filesystem.ImportSegmentCache {
	c := filesystem.NewImportSegmentCache(0)
	if rh.segmentStore != nil {
		if store := rh.segmentStore(); store != nil {
			c.WithFallback(store)
		}
	}
	return c
}

// NewProcessor creates a new RAR processor
func NewProcessor(poolManager pool.Manager, configGetter config.ConfigGetter) Processor {
	return &rarProcessor{
		log:          slog.Default().With("component", "rar-processor"),
		poolManager:  poolManager,
		configGetter: configGetter,
	}
}

// CreateFileMetadataFromRarContent creates FileMetadata from RarContent for the metadata system.
// Delegates to archive.NewFileMetadataFromContent so the mapping stays shared with
// non-RAR callers (e.g. ISO expansion).
func (rh *rarProcessor) CreateFileMetadataFromRarContent(
	Content Content,
	sourceNzbPath string,
	releaseDate int64,
	nzbdavId string,
) *metapb.FileMetadata {
	return archive.NewFileMetadataFromContent(Content, sourceNzbPath, releaseDate, nzbdavId)
}

// AnalyzeRarContentFromNzb analyzes a RAR archive directly from NZB data without downloading
// This implementation uses NewArchiveIterator with UsenetFileSystem to analyze RAR structure and stream data from Usenet
// Returns an array of files to be added to the metadata with all the info and segments for each file
func (rh *rarProcessor) AnalyzeRarContentFromNzb(ctx context.Context, rarFiles []parser.ParsedFile, password string, progressTracker *progress.Tracker) ([]Content, error) {
	if rh.poolManager == nil {
		return nil, errors.NewNonRetryableError("no pool manager available", nil)
	}

	cfg := rh.configGetter()
	// Reader-parallelism bound only — actual connection use is gated by the
	// pool manager's global import connection budget inside each reader.
	maxConcurrentVolumes := max(min(cfg.TotalProviderConnections(), len(rarFiles)), 1)
	readTimeout := time.Duration(cfg.Import.ReadTimeoutSeconds) * time.Second
	if readTimeout == 0 {
		readTimeout = 5 * time.Minute
	}
	allowNestedRarExtraction := true
	if cfg.Import.AllowNestedRarExtraction != nil {
		allowNestedRarExtraction = *cfg.Import.AllowNestedRarExtraction
	}

	// Normalize RAR part filenames (e.g., part010 -> part10) for consistent processing
	// Check if any files have no extension or if there are duplicate filenames - if so, we'll treat it as allFilesNoExt and add extensions
	// seenNames detects obfuscated archives where every volume has the same name (or no extension).
	// We break on the first duplicate found — that's sufficient to identify the obfuscated case.
	allFilesNoExt := false
	seenNames := make(map[string]struct{})
	for _, file := range rarFiles {
		if !archive.HasExtension(file.Filename) {
			allFilesNoExt = true
			break
		}
		// Duplicate filename detected: this is an obfuscated multi-volume set where
		// all parts share the same name. Treat as no-extension so we assign synthetic
		// partXX.rar names to distinguish each volume.
		if _, exists := seenNames[file.Filename]; exists {
			allFilesNoExt = true
			break
		}
		seenNames[file.Filename] = struct{}{}
	}

	// Get base filename from first file if all files have no extension
	baseFilename := ""
	if allFilesNoExt {
		slices.SortFunc(rarFiles, func(a, b parser.ParsedFile) int {
			return strings.Compare(a.Filename, b.Filename)
		})
		// Use the first file's name as the base for all parts (stripping any added extension)
		if len(rarFiles) > 0 {
			baseFilename = rarFiles[0].Filename
			if ext := filepath.Ext(baseFilename); ext != "" {
				baseFilename = strings.TrimSuffix(baseFilename, ext)
			}
		}
	}

	normalizedFiles := make([]parser.ParsedFile, len(rarFiles))
	for i, file := range rarFiles {
		normalizedFiles[i] = file
		// Use OriginalIndex to preserve part numbering from original NZB order
		// Pass total file count for zero-padding and base filename for unified naming
		normalizedFiles[i].Filename = normalizeRarPartFilename(file.Filename, file.OriginalIndex, allFilesNoExt, len(rarFiles), baseFilename)
	}

	// Create Usenet filesystem for RAR access - this enables the iterator to access
	// RAR part files directly from Usenet without downloading. Header analysis only
	// reads initial volume headers, so prefetch is capped at 1 to prevent downloading
	// excess payload segments across multi-volume archives.
	headerAnalysisPrefetch := 1
	// Import-scoped segment cache: rardecode's parallel volume reads and repeated
	// header probing frequently revisit the same leading segments across volumes.
	// Bounded and released (by dropping the reference) when this analysis pass returns.
	segStore := rh.newSegmentCache()
	defer segStore.LogStats(ctx, rh.log, "rar-header")
	ufs := filesystem.NewUsenetFileSystem(ctx, rh.poolManager, normalizedFiles, headerAnalysisPrefetch, progressTracker, readTimeout, segStore)

	// Extract filenames for first part detection
	fileNames := make([]string, len(normalizedFiles))
	for i, file := range normalizedFiles {
		fileNames[i] = file.Filename
	}

	// Find the first RAR part using intelligent detection
	var volumes fs.FS = ufs
	var mainRarFile string
	set, err := rh.newPartialSet(ctx, ufs, fileNames, 1, maxConcurrentVolumes)
	if set != nil && allFilesNoExt {
		err = set.fail("its volumes have no usable names")
	}
	if err == nil && set != nil {
		volumes, mainRarFile = set, set.first
	} else if err == nil {
		mainRarFile, err = rh.getFirstRarPart(fileNames)
	}
	if err != nil {
		return nil, err
	}

	start := time.Now()
	rh.log.InfoContext(ctx, "Starting RAR analysis",
		"main_file", mainRarFile,
		"total_parts", len(normalizedFiles),
		"has_password", password != "")

	// Build options with password if provided
	opts := []rardecode.Option{rardecode.FileSystem(volumes), rardecode.SkipCheck}
	if password != "" {
		opts = append(opts, rardecode.Password(password))
		rh.log.DebugContext(ctx, "Using password to unlock RAR archive", "archive", mainRarFile)
	}

	if len(normalizedFiles) > 1 {
		opts = append(opts, rardecode.ParallelRead(true), rardecode.MaxConcurrentVolumes(maxConcurrentVolumes))
		// A volume whose headers were read but whose tail article is gone
		// from every provider still describes its file layout. Keep the
		// import going: the missing bytes surface as a hole at read time
		// (zero-fill / PAR2 repair) instead of failing the whole release for
		// an end-of-archive block nobody needs. A partial import cannot: the
		// headers that are gone may name a video.
		if set == nil {
			opts = append(opts, rardecode.TolerateVolumeTailError(usenet.IsArticleNotFound))
		}
	}

	// Check context before expensive archive analysis operation
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Create iterator for memory-efficient archive traversal
	aggregatedFiles, err := rardecode.ListArchiveInfo(mainRarFile, opts...)
	if err != nil {
		// Check if error indicates incomplete RAR archive with missing volume segments
		return nil, errors.NewNonRetryableError(fmt.Sprintf("failed to iterate RAR archive %q", mainRarFile), err)
	}

	if len(aggregatedFiles) == 0 && set == nil {
		return nil, errors.NewNonRetryableError("no valid files found in RAR archive", nil)
	}

	listed := aggregatedFiles // with the files that are left out
	aggregatedFiles, compressions, err := rh.listMembers(ctx, volumes, set, aggregatedFiles, maxConcurrentVolumes)
	if err != nil {
		return nil, err
	}

	// Guard against truncated volume following. rardecode computes each next volume
	// name from a fixed digit width, so a set numbered without consistent padding
	// (e.g. part09 → part010) can make it stop early; a genuinely incomplete upload
	// stops early too. When that happens the analysis still succeeds but only covers
	// the volumes it reached, leaving the file's declared size far larger than the
	// segments backing it — which only surfaces as an unplayable file at read time.
	// Compare the file payload rardecode followed against the total bytes present in
	// the supplied volumes and fail loudly here instead.
	// A partial import judges each file instead.
	if set == nil {
		if err := checkVolumeCoverage(ctx, rh.log, listed, normalizedFiles, mainRarFile); err != nil {
			return nil, err
		}
	}

	duration := time.Since(start)
	rh.log.InfoContext(ctx, "RAR analysis completed", "duration_s", duration.Seconds(), "files_in_archive", len(aggregatedFiles))

	// Check context before conversion phase
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Convert iterator results to RarContent
	// Note: AES credentials are extracted per-file, not per-archive
	Contents, err := rh.convertAggregatedFilesToRarContent(ctx, set, aggregatedFiles, normalizedFiles, compressions)
	if err != nil {
		return nil, errors.NewNonRetryableError("failed to convert iterator results to RarContent", err)
	}

	// Check for nested RAR archives and process them
	if allowNestedRarExtraction {
		Contents, err = rh.detectAndProcessNestedRars(ctx, Contents)
		if err != nil {
			return nil, errors.NewNonRetryableError("failed to process nested RAR archives", err)
		}
	}

	// Fail loudly if any analyzed file's declared size is not backed by its segments —
	// the fingerprint of a truncated / not-fully-regrouped volume set. Without this the
	// corruption passes import and only surfaces later as a health-check metadata gap.
	if err := checkAnalyzedContentCoverage(ctx, rh.log, Contents); err != nil {
		return nil, err
	}

	return Contents, nil
}

// volumeCoverageMinPercent is the minimum fraction of the supplied volume bytes
// that rardecode must have actually followed for the analysis to be trusted. RAR
// per-volume headers and recovery records account for only a small overhead, so a
// complete stored set covers well above this; falling far below it means volume
// following stopped early (bad numbering) or the upload is genuinely incomplete.
const volumeCoverageMinPercent = 80

// checkVolumeCoverage fails when rardecode followed far fewer volume bytes than the
// supplied volumes contain — the signature of truncated volume following. It sums
// the file payload across all analyzed parts and compares it to the total size of
// the input volumes. Returns nil when coverage cannot be judged (no input bytes).
func checkVolumeCoverage(ctx context.Context, log *slog.Logger, aggregatedFiles []rardecode.ArchiveFileInfo, volumes []parser.ParsedFile, mainRarFile string) error {
	var inputBytes int64
	for _, v := range volumes {
		if v.Size > 0 {
			inputBytes += v.Size
		}
	}
	if inputBytes <= 0 {
		return nil // sizes unknown — nothing to compare against
	}

	var followedBytes int64
	referenced := make(map[string]struct{})
	for _, af := range aggregatedFiles {
		for _, part := range af.Parts {
			if part.PackedSize > 0 {
				followedBytes += part.PackedSize
			}
			referenced[filepath.Base(part.Path)] = struct{}{}
		}
	}

	if followedBytes*100 >= inputBytes*volumeCoverageMinPercent {
		return nil
	}

	log.ErrorContext(ctx, "RAR volume following covered far fewer bytes than the supplied volumes contain; the set is truncated (check volume numbering/padding or missing volumes)",
		"main_file", mainRarFile,
		"followed_bytes", followedBytes,
		"input_bytes", inputBytes,
		"volumes_referenced", len(referenced),
		"volumes_supplied", len(volumes),
		"coverage_percent", followedBytes*100/inputBytes,
	)
	return errors.NewNonRetryableError(
		fmt.Sprintf("RAR archive %q is incomplete: only %d of its %d volumes can be read%s",
			mainRarFile, len(referenced), len(volumes), missingVolumesNote(volumes)),
		nil,
	)
}

// missingVolumesNote names the volumes that the numbering of a set skips, or returns
// "" if it skips none.
func missingVolumesNote(volumes []parser.ParsedFile) string {
	present := make(map[int]bool, len(volumes))
	first, last := math.MaxInt, 0
	for _, v := range volumes {
		if _, num, ok := rarVolumeNumber(v.Filename); ok {
			present[num] = true
			first, last = min(first, num), max(last, num)
		}
	}
	const maxNamed = 3
	var named []string
	missing := 0
	// A set can only skip about as many volumes as it has: more means that the
	// numbers are no volume numbers.
	if last-first > 2*len(volumes) {
		return ""
	}
	for num := first; num < last; num++ {
		if !present[num] {
			if missing++; missing <= maxNamed {
				named = append(named, strconv.Itoa(num))
			}
		}
	}
	switch {
	case missing == 0:
		return ""
	case missing == 1:
		return fmt.Sprintf(", volume %s is missing", named[0])
	case missing > maxNamed:
		return fmt.Sprintf(", volumes %s and %d more are missing", strings.Join(named, ", "), missing-maxNamed)
	default:
		return fmt.Sprintf(", volumes %s are missing", strings.Join(named, ", "))
	}
}

// contentCoverageMinPercent is the minimum fraction of a file's declared size that
// its mapped segments must cover for the analysis to be trusted. The segments carry
// the packed payload, which equals the declared size for STORED files; compressed files
// are measured against their packed size instead.
const contentCoverageMinPercent = 99

// checkAnalyzedContentCoverage fails loudly when an analyzed file's declared size is not
// actually backed by segments. This is the signature of a set whose volumes were dropped
// or never regrouped (e.g. a per-volume-obfuscated set that stayed shattered): rardecode
// still reports the inner file's full size from the header while only one volume of
// segments is mapped. checkVolumeCoverage cannot see this — it only judges the volumes
// within a single analyzed group, so a shattered set looks like a "complete" one-volume
// archive to it. Validating declared-size-vs-mapped-segments here converts what would
// otherwise surface as an unplayable file / health "metadata gap" into an import failure.
func checkAnalyzedContentCoverage(ctx context.Context, log *slog.Logger, contents []Content) error {
	for _, c := range contents {
		if c.IsDirectory || c.Size <= 0 {
			continue
		}

		expected := c.Size
		if c.Compression != nil {
			expected = c.Compression.PackedSize
		}
		var covered int64
		if len(c.NestedSources) > 0 {
			// Nested (encrypted-outer) files read through inner offsets; their coverage
			// is the sum of each source's contribution, validated in detail elsewhere.
			for _, ns := range c.NestedSources {
				covered += ns.InnerLength
			}
		} else {
			covered = segmentBytes(c.Segments)
		}

		if covered*100 >= expected*contentCoverageMinPercent {
			continue
		}

		log.ErrorContext(ctx, "RAR-analyzed file is not fully backed by segments; the volume set is truncated or was not fully regrouped",
			"file", c.Filename,
			"declared_size", expected,
			"covered_bytes", covered,
			"coverage_percent", covered*100/expected,
		)
		return errors.NewNonRetryableError(
			fmt.Sprintf("RAR file %q is incomplete: the volumes hold only %.1f of its %.1f MB, so one or more are probably missing",
				c.Filename, float64(covered)/1e6, float64(expected)/1e6),
			nil,
		)
	}
	return nil
}

// memberKey identifies an archive member by where its data starts.
type memberKey struct {
	volume string
	offset int64
}

func keyOf(af rardecode.ArchiveFileInfo) memberKey {
	if len(af.Parts) == 0 {
		return memberKey{}
	}
	return memberKey{af.Parts[0].Path, af.Parts[0].DataOffset}
}

// readCompressions returns how to unpack each compressed member that can be
// unpacked on open (small, unencrypted, not part of a solid block), and why the
// headers of the other small ones could not be used.
func (rh *rarProcessor) readCompressions(ctx context.Context, fsys fs.FS, files []rardecode.ArchiveFileInfo, workers int) (map[memberKey]*metapb.Compression, map[memberKey]error) {
	var mu sync.Mutex
	out := make(map[memberKey]*metapb.Compression)
	errs := make(map[memberKey]error)
	limits := rh.configGetter().GetImportUnpackLimits()
	p := concpool.New().WithMaxGoroutines(workers)
	for _, af := range files {
		if !af.Compressed || af.AnyEncrypted || len(af.Parts) == 0 ||
			!archive.CanUnpackOnOpen(limits, af.Name, af.TotalPackedSize, af.TotalUnpackedSize) {
			continue
		}
		p.Go(func() {
			if ctx.Err() != nil {
				return
			}
			header, err := readRarHeader(fsys, af)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[keyOf(af)] = err
				return
			}
			out[keyOf(af)] = &metapb.Compression{PackedSize: af.TotalPackedSize, RarHeader: header}
		})
	}
	p.Wait()
	if len(errs) > 0 && ctx.Err() == nil {
		for _, err := range errs {
			rh.log.WarnContext(ctx, "Compressed files in RAR archive cannot be unpacked on open", "files", len(errs), "first_error", err)
			break
		}
	}
	return out, errs
}

func readRarHeader(fsys fs.FS, af rardecode.ArchiveFileInfo) ([]byte, error) {
	return readPartHeader(fsys, af, len(af.Parts)-1)
}

func readPartHeader(fsys fs.FS, af rardecode.ArchiveFileInfo, part int) ([]byte, error) {
	last := af.Parts[part]
	f, err := fsys.Open(last.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s, ok := f.(io.Seeker)
	if !ok {
		return nil, fmt.Errorf("volume %q does not support seeking", last.Path)
	}
	// Nearly all headers fit the small window, which rarely needs a second article.
	for _, window := range []int64{1 << 10, compressed.RarHeaderWindow} {
		start := max(0, last.DataOffset-window)
		if _, err := s.Seek(start, io.SeekStart); err != nil {
			return nil, err
		}
		before := make([]byte, last.DataOffset-start)
		if _, err := io.ReadFull(f, before); err != nil {
			return nil, err
		}
		header, err := compressed.RarHeader(before, af.TotalPackedSize, af.TotalUnpackedSize)
		if err == nil {
			return header, nil
		}
		if stderrors.Is(err, compressed.ErrIncomplete) {
			return nil, err
		}
		if start == 0 || window == compressed.RarHeaderWindow || !stderrors.Is(err, compressed.ErrNoRarHeader) {
			return nil, fmt.Errorf("%w: %w", compressed.ErrUnsupported, err)
		}
	}
	return nil, compressed.ErrUnsupported // not reached
}

// checkForCompressedFiles validates that media files in the archive can be served.
// Members in compressions are unpacked on open; other compressed media files cannot be
// streamed. Remaining non-media sidecars (such as .nfo or .txt) are ignored so stored
// media files can proceed.
func (rh *rarProcessor) checkForCompressedFiles(aggregatedFiles []rardecode.ArchiveFileInfo, compressions map[memberKey]*metapb.Compression) error {
	limits := archive.DescribeUnpackLimits(rh.configGetter().GetImportUnpackLimits())
	hasStoredMedia := false
	for _, file := range aggregatedFiles {
		isMedia := archive.IsStreamableOrMediaFile(file.Name)
		if file.Compressed && compressions[keyOf(file)] == nil {
			if isMedia {
				compressionInfo := ""
				if file.CompressionMethod != "" {
					compressionInfo = fmt.Sprintf(" (uses %s compression)", file.CompressionMethod)
				}
				return errors.NewNonRetryableError(
					fmt.Sprintf("compressed file cannot be unpacked: %s%s; %s", file.Name, compressionInfo, limits),
					nil,
				)
			}
		} else if isMedia {
			hasStoredMedia = true
		}
	}
	// If the archive contains ONLY non-media files and ALL of them are compressed,
	// fail fast if none are stored.
	if !hasStoredMedia {
		for _, file := range aggregatedFiles {
			if file.Compressed && compressions[keyOf(file)] == nil {
				return errors.NewNonRetryableError(
					fmt.Sprintf("compressed file cannot be unpacked: %s; %s", file.Name, limits),
					nil,
				)
			}
		}
	}
	return nil
}

// getFirstRarPart finds and returns the filename of the first part of a RAR archive
// This method prioritizes .rar files over .part001.rar over .r00 files
func (rh *rarProcessor) getFirstRarPart(rarFileNames []string) (string, error) {
	if len(rarFileNames) == 0 {
		return "", errors.NewNonRetryableError("no RAR files provided", nil)
	}

	// If only one file, return it
	if len(rarFileNames) == 1 {
		return rarFileNames[0], nil
	}

	// Group files by base name and find first parts
	type candidateFile struct {
		filename string
		baseName string
		partNum  int
		priority int // Lower number = higher priority
	}

	var candidates []candidateFile

	for _, filename := range rarFileNames {
		base, part := rh.parseRarFilename(filename)

		// Only consider files that are actually first parts (part 0)
		if part != 0 {
			continue
		}

		// Determine priority based on file extension pattern
		priority := rh.getRarFilePriority(filename)

		candidates = append(candidates, candidateFile{
			filename: filename,
			baseName: base,
			partNum:  part,
			priority: priority,
		})
	}

	if len(candidates) == 0 {
		return "", errors.NewNonRetryableError("no valid first RAR part found in archive", nil)
	}

	// Sort by priority (lower number = higher priority), then by filename for consistency
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.priority < best.priority ||
			(candidate.priority == best.priority && candidate.filename < best.filename) {
			best = candidate
		}
	}

	rh.log.DebugContext(context.Background(), "Selected first RAR part",
		"filename", best.filename,
		"base_name", best.baseName,
		"priority", best.priority,
		"total_candidates", len(candidates))

	return best.filename, nil
}

// getRarFilePriority returns the priority for different RAR file types
// Lower number = higher priority
func (rh *rarProcessor) getRarFilePriority(filename string) int {
	lowerName := strings.ToLower(filename)

	// Priority 1: .rar files (main archive)
	if strings.HasSuffix(lowerName, ".rar") && !strings.Contains(lowerName, ".part") {
		return 1
	}

	// Priority 2: .part001.rar, .part01.rar patterns
	if strings.Contains(lowerName, ".part") && strings.HasSuffix(lowerName, ".rar") {
		return 2
	}

	// Priority 3: .r00 patterns
	if strings.Contains(lowerName, ".r0") {
		return 3
	}

	// Priority 4: .001 numeric patterns
	if len(lowerName) > 4 && lowerName[len(lowerName)-4:len(lowerName)-3] == "." {
		return 4
	}

	// Priority 5: Everything else
	return 5
}

// parseRarFilename extracts base name and part number from RAR filename
// This is a simplified version of the logic from processor.go
func (rh *rarProcessor) parseRarFilename(filename string) (base string, part int) {
	lowerFilename := strings.ToLower(filename)

	// Pattern 1: filename.part###.rar (e.g., movie.part001.rar, movie.part01.rar)
	if matches := PartPattern.FindStringSubmatch(filename); len(matches) > 2 {
		base = matches[1]
		if partNum := archive.ParseInt(matches[2]); partNum >= 0 {
			// Convert 1-based part numbers to 0-based (part001 becomes 0, part002 becomes 1)
			if partNum > 0 {
				part = partNum - 1
			}
			return base, part
		}
	}

	// Pattern 2: filename.rar (first part)
	if strings.HasSuffix(lowerFilename, ".rar") {
		base = strings.TrimSuffix(filename, filepath.Ext(filename))
		return base, 0 // First part
	}

	// Pattern 3: filename.r## or filename.r### (e.g., movie.r00, movie.r01)
	if matches := RPattern.FindStringSubmatch(filename); len(matches) > 2 {
		base = matches[1]
		if partNum := archive.ParseInt(matches[2]); partNum >= 0 {
			// .r00 is part 0, .r01 is part 1, etc.
			return base, partNum
		}
	}

	// Pattern 3b: old-style rollover volumes .s##..z## (continuation after .r99).
	// The extension letter rolls r→s→…→z, so the part number stays contiguous:
	// .r00=0, .r99=99, .s00=100, …, .z99=899 — keeping volumes correctly ordered.
	if matches := RollVolPattern.FindStringSubmatch(filename); len(matches) > 3 {
		base = matches[1]
		letter := strings.ToLower(matches[2])[0]
		if nn := archive.ParseInt(matches[3]); nn >= 0 {
			return base, int(letter-'r')*100 + nn
		}
	}

	// Pattern 4: filename.### (numeric extensions like .001, .002)
	if matches := NumericPattern.FindStringSubmatch(filename); len(matches) > 2 {
		base = matches[1]
		if partNum := archive.ParseInt(matches[2]); partNum >= 0 {
			// .001 becomes part 0, .002 becomes part 1, etc.
			if partNum > 0 {
				part = partNum - 1
			}
			return base, part
		}
	}

	// Unknown pattern - return filename as base with high part number (sorts last)
	return filename, 999999
}

// convertAggregatedFilesToRarContent converts rarlist.AggregatedFile results to RarContent
// Note: AES credentials are extracted per-file from each file's first part, similar to
// the reference implementation in github.com/javi11/rardecode/blob/main/examples/rarextract/main.go
func (rh *rarProcessor) convertAggregatedFilesToRarContent(ctx context.Context, set *partialSet, aggregatedFiles []rardecode.ArchiveFileInfo, rarFiles []parser.ParsedFile, compressions map[memberKey]*metapb.Compression) ([]Content, error) {
	// Build a width-tolerant lookup for rar parts. rardecode follows a set by
	// computing fixed-width volume names (e.g. ...part10.rar after ...part09.rar),
	// while the NZB may use different padding (...part010.rar). Matching part.Path
	// only by exact name would drop every volume past the first width change, so the
	// locator falls back to a (set, scheme, volume-number) key.
	fileIndex := newPartLocator[*parser.ParsedFile](len(rarFiles))
	for i := range rarFiles {
		pf := &rarFiles[i]
		fileIndex.add(pf.Filename, pf)
	}

	out := make([]Content, 0, len(aggregatedFiles))

	for _, af := range aggregatedFiles {
		compression := compressions[keyOf(af)]
		if af.Compressed && compression == nil {
			set.lose(af.Name)
			rh.log.DebugContext(ctx, "Skipping compressed file in RAR archive", "file", af.Name)
			continue
		}

		// Normalize backslashes in path (Windows-style paths in RAR archives)
		normalizedName := strings.ReplaceAll(af.Name, "\\", "/")

		// Extract AES credentials from this file's first part (if encrypted)
		// Each file can have its own encryption credentials
		var aesKey, aesIV []byte
		var nzbdavID string
		var firstSegBytes []byte
		if len(af.Parts) > 0 {
			firstPart := af.Parts[0]
			if firstPart.AesKey != nil {
				aesKey = firstPart.AesKey
				aesIV = firstPart.AesIV
			}

			// Also extract ID and warm first-segment bytes from the first part
			if pf, ok := fileIndex.get(firstPart.Path); ok {
				nzbdavID = pf.NzbdavID
				if firstPart.DataOffset == 0 && len(pf.FirstSegmentBytes) > 0 {
					firstSegBytes = pf.FirstSegmentBytes
				}
			}
		}

		rc := Content{
			InternalPath:      normalizedName,
			Filename:          filepath.Base(normalizedName),
			Size:              af.TotalUnpackedSize,
			PackedSize:        af.TotalPackedSize,
			AesKey:            aesKey,
			AesIV:             aesIV,
			NzbdavID:          nzbdavID,
			FirstSegmentBytes: firstSegBytes,
			Compression:       compression,
		}

		var fileSegments []*metapb.SegmentData

		for partIdx, part := range af.Parts {
			if part.PackedSize <= 0 {
				continue
			}

			pf, ok := fileIndex.get(part.Path)
			if !ok {
				rh.log.WarnContext(ctx, "RAR part not found among parsed NZB files", "part_path", part.Path, "file", af.Name)
				continue
			}

			// Extract the slice of this part's bytes that belong to the aggregated file.
			sliced, covered, err := slicePartSegments(pf.Segments, part.DataOffset, part.PackedSize)
			if err != nil {
				rh.log.ErrorContext(ctx, "Failed slicing part segments", "error", err, "part_path", part.Path, "file", af.Name)
				continue
			}

			// Attempt to patch missing segments if needed. A patch would break the
			// decoder, and a partial import takes whole files only, so those files
			// are dropped below instead.
			originalCovered := covered
			if compression == nil && set == nil {
				sliced, covered, err = patchMissingSegment(sliced, part.PackedSize, covered)
			}
			if err != nil {
				return nil, errors.NewNonRetryableError(
					fmt.Sprintf("incomplete NZB data for %s (part %s): %v",
						af.Name, filepath.Base(part.Path), err), nil)
			}

			// Log if patching was applied
			if covered > originalCovered {
				shortfall := covered - originalCovered
				lastSeg := sliced[len(sliced)-1]
				rh.log.WarnContext(ctx, "Patched missing segment at end of part",
					"file", af.Name,
					"part_index", partIdx,
					"part_path", filepath.Base(part.Path),
					"shortfall", shortfall,
					"duplicated_segment", lastSeg.Id)
			}

			// Append maintaining order: parts order then segment order within part.
			fileSegments = append(fileSegments, sliced...)
		}

		if (compression != nil || set != nil) && segmentBytes(fileSegments) != af.TotalPackedSize {
			set.lose(af.Name)
			rh.log.WarnContext(ctx, "Skipping incomplete file in RAR archive", "file", af.Name)
			continue
		}

		rc.Segments = fileSegments
		out = append(out, rc)
	}

	return out, nil
}

func segmentBytes(segments []*metapb.SegmentData) (n int64) {
	for _, s := range segments {
		n += s.EndOffset - s.StartOffset + 1
	}
	return n
}

// patchMissingSegment attempts to patch a missing segment at the end of a part by duplicating
// the last available segment. This is used when NZB data is incomplete but the gap is small
// enough to be filled with a duplicate segment (typically ≤800KB for a single missing segment).
//
// Parameters:
//   - segments: the current slice of segments covering part of the expected data
//   - expectedSize: the total size in bytes that should be covered
//   - coveredSize: the actual size in bytes covered by the segments
//
// Returns:
//   - patched segments slice with the duplicate segment appended
//   - new covered size after patching
//   - error if patching is not possible (multiple segments missing or no segments to duplicate)
func patchMissingSegment(segments []*metapb.SegmentData, expectedSize, coveredSize int64) ([]*metapb.SegmentData, int64, error) {
	shortfall := expectedSize - coveredSize
	if shortfall <= 0 {
		// No patching needed
		return segments, coveredSize, nil
	}

	const maxSingleSegmentSize = 800000 // ~800KB, typical segment is ~768KB

	// Check if the shortfall is small enough to be a single missing segment
	if shortfall > maxSingleSegmentSize {
		return nil, 0, errors.NewNonRetryableError(
			fmt.Sprintf("missing %d bytes exceeds single segment threshold (%d bytes), cannot auto-patch", shortfall, maxSingleSegmentSize), nil)
	}

	// Check if we have segments to duplicate
	if len(segments) == 0 {
		return nil, 0, errors.NewNonRetryableError("no segments available to duplicate for patching", nil)
	}

	// Duplicate the last segment to fill the gap
	lastSeg := segments[len(segments)-1]
	patchSeg := &metapb.SegmentData{
		Id:          lastSeg.Id,
		StartOffset: lastSeg.StartOffset,
		EndOffset:   lastSeg.StartOffset + shortfall - 1,
		SegmentSize: lastSeg.SegmentSize,
	}

	patchedSegments := append(segments, patchSeg)
	newCovered := coveredSize + shortfall

	return patchedSegments, newCovered, nil
}

// isRarArchiveFile checks if a filename looks like a RAR archive file
// (single volume or any part of a multi-volume set).
func isRarArchiveFile(filename string) bool {
	lower := strings.ToLower(filename)
	if strings.HasSuffix(lower, ".rar") {
		return true
	}
	if RPattern.MatchString(lower) {
		return true
	}
	if RollVolPattern.MatchString(lower) {
		return true
	}
	return false
}

// UnpackNested replaces the RAR sets in the contents of an archive of any format
// with the files they hold. It fails if one of them cannot be unpacked.
func UnpackNested(ctx context.Context, poolManager pool.Manager, configGetter config.ConfigGetter, segmentStore func() usenet.SegmentStore, contents []Content) ([]Content, error) {
	rh := &rarProcessor{
		log:          slog.Default().With("component", "rar-processor"),
		poolManager:  poolManager,
		configGetter: configGetter,
		segmentStore: segmentStore,
	}
	return rh.detectAndProcessNestedRars(ctx, contents)
}

// ExtractNestedRars unpacks each RAR set in contents independently, honoring the
// allow_nested_rar_extraction setting. A set that fails is returned in rest.
func (rh *rarProcessor) ExtractNestedRars(ctx context.Context, contents []Content) (extracted, rest []Content) {
	if allow := rh.configGetter().Import.AllowNestedRarExtraction; allow != nil && !*allow {
		return nil, contents
	}
	var sets [][]Content
	sets, rest = rh.groupRarSets(contents)
	for _, set := range sets {
		files, err := rh.detectAndProcessNestedRars(ctx, set)
		if err == nil {
			err = checkAnalyzedContentCoverage(ctx, rh.log, files)
		}
		if err != nil {
			rh.log.WarnContext(ctx, "Keeping nested RAR set unextracted",
				"first_file", set[0].Filename, "volumes", len(set), "error", err)
			if ctx.Err() == nil && archive.PartialImportFrom(ctx).NoteIncomplete() {
				for i := range set {
					set[i].Err = err
				}
			}
			rest = append(rest, set...)
			continue
		}
		extracted = append(extracted, files...)
	}
	return extracted, rest
}

// groupRarSets splits contents into RAR volume sets and other files. Volumes
// are matched by base name; equally named sets (CD1/x.rar, CD2/x.rar) are told
// apart by folder.
func (rh *rarProcessor) groupRarSets(contents []Content) (sets [][]Content, other []Content) {
	byBase := make(map[string][]Content)
	var order []string
	for _, c := range contents {
		if c.IsDirectory || !isRarArchiveFile(c.Filename) {
			other = append(other, c)
			continue
		}
		base, _ := rh.parseRarFilename(c.Filename)
		if _, ok := byBase[base]; !ok {
			order = append(order, base)
		}
		byBase[base] = append(byBase[base], c)
	}
	for _, base := range order {
		names := make(map[string]struct{})
		byDir := make(map[string][]Content)
		var dirs []string
		for _, c := range byBase[base] {
			names[c.Filename] = struct{}{}
			dir := path.Dir(strings.ReplaceAll(c.InternalPath, "\\", "/"))
			if _, ok := byDir[dir]; !ok {
				dirs = append(dirs, dir)
			}
			byDir[dir] = append(byDir[dir], c)
		}
		if len(names) == len(byBase[base]) {
			sets = append(sets, byBase[base])
			continue
		}
		for _, dir := range dirs {
			sets = append(sets, byDir[dir])
		}
	}
	return sets, other
}

// detectAndProcessNestedRars checks if any outer RAR Contents are themselves RAR archives.
// If so, it analyzes the inner RARs and replaces them with their extracted contents.
// Non-RAR contents are passed through unchanged.
func (rh *rarProcessor) detectAndProcessNestedRars(ctx context.Context, outerContents []Content) ([]Content, error) {
	// Separate outer contents into RAR archives and non-RAR files
	var nonRarContents []Content
	rarContentsByBase := make(map[string][]Content) // base name → RAR volume contents

	for _, c := range outerContents {
		if c.IsDirectory || !isRarArchiveFile(c.Filename) {
			nonRarContents = append(nonRarContents, c)
			continue
		}
		base, _ := rh.parseRarFilename(c.Filename)
		rarContentsByBase[base] = append(rarContentsByBase[base], c)
	}

	if len(rarContentsByBase) == 0 {
		return outerContents, nil
	}

	rh.log.InfoContext(ctx, "Detected nested RAR archives",
		"rar_groups", len(rarContentsByBase),
		"non_rar_files", len(nonRarContents))

	var result []Content
	result = append(result, nonRarContents...)

	for base, innerRarContents := range rarContentsByBase {
		// Sort by part number for correct volume order
		slices.SortFunc(innerRarContents, func(a, b Content) int {
			_, partA := rh.parseRarFilename(a.Filename)
			_, partB := rh.parseRarFilename(b.Filename)
			return partA - partB
		})

		innerFiles, err := rh.processNestedRarContent(ctx, innerRarContents)
		if err != nil {
			return nil, fmt.Errorf("failed to process nested RAR %q: %w", base, err)
		}

		if len(innerFiles) == 0 && !archive.PartialImportFrom(ctx).IsActive() {
			return nil, fmt.Errorf("nested RAR %q contained no extractable files", base)
		}

		result = append(result, innerFiles...)
	}

	return result, nil
}

// processNestedRarContent analyzes inner RAR volumes and maps their files back
// to outer RAR segments. For unencrypted outer RARs, it flattens segments directly.
// For encrypted outer RARs, it creates NestedSource entries.
func (rh *rarProcessor) processNestedRarContent(ctx context.Context, innerRarContents []Content) ([]Content, error) {
	cfg := rh.configGetter()
	// Reader-parallelism bound only — actual connection use is gated by the
	// pool manager's global import connection budget inside each reader.
	maxConcurrentVolumes := max(min(cfg.TotalProviderConnections(), len(innerRarContents)), 1)
	readTimeout := time.Duration(cfg.Import.ReadTimeoutSeconds) * time.Second
	if readTimeout == 0 {
		readTimeout = 5 * time.Minute
	}

	// Determine if outer RAR is encrypted (check first volume)
	outerEncrypted := len(archive.EncryptedSources(innerRarContents[0])) > 0

	// Build DecryptingFileEntry for each inner RAR volume
	entries := make([]filesystem.DecryptingFileEntry, 0, len(innerRarContents))
	for _, c := range innerRarContents {
		entry := archive.DecryptingEntry(c)
		if !outerEncrypted && c.PackedSize > 0 { // 7z members have none
			entry.DecryptedSize = c.PackedSize
		}
		entries = append(entries, entry)
	}

	// Create filesystem for reading inner RAR volumes.
	// Header analysis only reads initial volume headers, so prefetch is capped at 1.
	headerAnalysisPrefetch := 1
	// Import-scoped segment cache, private to this nested-RAR analysis pass.
	segStore := rh.newSegmentCache()
	defer segStore.LogStats(ctx, rh.log, "rar-nested")
	dfs := filesystem.NewDecryptingFileSystem(ctx, rh.poolManager, entries, headerAnalysisPrefetch, readTimeout, segStore)

	// Find the first inner RAR part
	fileNames := make([]string, len(innerRarContents))
	for i, c := range innerRarContents {
		fileNames[i] = c.Filename
	}

	var volumes fs.FS = dfs
	var mainRarFile string
	set, err := rh.newPartialSet(ctx, dfs, fileNames, archive.NestedDepth(ctx), maxConcurrentVolumes)
	if err == nil && set != nil {
		volumes, mainRarFile = set, set.first
	} else if err == nil {
		mainRarFile, err = rh.getFirstRarPart(fileNames)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find first inner RAR part: %w", err)
	}

	rh.log.InfoContext(ctx, "Analyzing inner RAR archive",
		"main_file", mainRarFile,
		"volumes", len(innerRarContents),
		"outer_encrypted", outerEncrypted)

	// Analyze inner RAR (no password — inner RAR is unencrypted)
	opts := []rardecode.Option{rardecode.FileSystem(volumes), rardecode.SkipCheck}
	if len(innerRarContents) > 1 {
		opts = append(opts, rardecode.ParallelRead(true), rardecode.MaxConcurrentVolumes(maxConcurrentVolumes))
	}
	aggregatedFiles, err := rardecode.ListArchiveInfo(mainRarFile, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to analyze inner RAR: %w", err)
	}

	if len(aggregatedFiles) == 0 && set == nil {
		return nil, nil
	}

	aggregatedFiles, compressions, err := rh.listMembers(ctx, volumes, set, aggregatedFiles, maxConcurrentVolumes)
	if err != nil {
		return nil, err
	}

	// Build a width-tolerant index of inner RAR volumes (same padding-mismatch
	// concern as the single-layer path — see partLocator).
	innerVolumeIndex := newPartLocator[*Content](len(innerRarContents))
	for i := range innerRarContents {
		c := &innerRarContents[i]
		innerVolumeIndex.add(c.Filename, c)
	}

	// Map inner files to outer segments
	var result []Content
	for _, af := range aggregatedFiles {
		compression := compressions[keyOf(af)]
		if af.Compressed && compression == nil {
			set.lose(af.Name)
			continue
		}
		normalizedName := strings.ReplaceAll(af.Name, "\\", "/")

		if outerEncrypted {
			content, err := rh.mapNestedFileEncrypted(ctx, af, normalizedName, innerVolumeIndex)
			if err != nil {
				rh.log.WarnContext(ctx, "Failed to map nested file (encrypted)", "file", af.Name, "error", err)
				set.lose(af.Name)
				continue
			}
			content.Compression = compression
			result = append(result, content)
		} else {
			content, err := rh.mapNestedFileFlat(ctx, af, normalizedName, innerVolumeIndex, set == nil && !af.Compressed)
			if err != nil {
				rh.log.WarnContext(ctx, "Failed to map nested file (flat)", "file", af.Name, "error", err)
				set.lose(af.Name)
				continue
			}
			if (compression != nil || set != nil) && segmentBytes(content.Segments) != af.TotalPackedSize {
				set.lose(af.Name)
				rh.log.WarnContext(ctx, "Skipping incomplete file in nested RAR", "file", af.Name)
				continue
			}
			content.Compression = compression
			result = append(result, content)
		}
	}

	return result, nil
}

// mapNestedFileFlat maps an inner file to flattened outer segments (unencrypted outer RAR).
// Combined offset = outer segment slicing at inner file's data offset within the inner volume.
func (rh *rarProcessor) mapNestedFileFlat(ctx context.Context, af rardecode.ArchiveFileInfo, normalizedName string, innerVolumeIndex partLocator[*Content], patch bool) (Content, error) {
	rc := Content{
		InternalPath: normalizedName,
		Filename:     filepath.Base(normalizedName),
		Size:         af.TotalUnpackedSize,
		PackedSize:   af.TotalPackedSize,
	}

	var fileSegments []*metapb.SegmentData

	for _, part := range af.Parts {
		if part.PackedSize <= 0 {
			continue
		}

		outerContent, ok := innerVolumeIndex.get(part.Path)
		if !ok {
			rh.log.WarnContext(ctx, "Inner RAR volume not found", "part_path", part.Path, "file", af.Name)
			continue
		}

		// Slice outer segments at the inner file's data offset
		sliced, covered, err := slicePartSegments(outerContent.Segments, part.DataOffset, part.PackedSize)
		if err != nil {
			rh.log.ErrorContext(ctx, "Failed slicing nested part segments", "error", err, "part_path", part.Path, "file", af.Name)
			continue
		}

		if patch { // otherwise the caller drops incomplete files
			sliced, _, err = patchMissingSegment(sliced, part.PackedSize, covered)
		}
		if err != nil {
			return Content{}, errors.NewNonRetryableError(
				fmt.Sprintf("incomplete nested NZB data for %s (part %s): %v", af.Name, filepath.Base(part.Path), err), nil)
		}

		fileSegments = append(fileSegments, sliced...)
	}

	rc.Segments = fileSegments
	return rc, nil
}

// mapNestedFileEncrypted maps an inner file to NestedSource entries (encrypted outer RAR).
// Each inner volume part becomes a separate NestedSource with its own AES credentials.
func (rh *rarProcessor) mapNestedFileEncrypted(ctx context.Context, af rardecode.ArchiveFileInfo, normalizedName string, innerVolumeIndex partLocator[*Content]) (Content, error) {
	rc := Content{
		InternalPath: normalizedName,
		Filename:     filepath.Base(normalizedName),
		Size:         af.TotalUnpackedSize,
		PackedSize:   af.TotalPackedSize,
	}

	for _, part := range af.Parts {
		if part.PackedSize <= 0 {
			continue
		}

		outerContent, ok := innerVolumeIndex.get(part.Path)
		if !ok {
			rh.log.WarnContext(ctx, "Inner RAR volume not found for encrypted nesting", "part_path", part.Path, "file", af.Name)
			continue
		}

		sources, err := archive.SliceNestedSources(archive.EncryptedSources(*outerContent), part.DataOffset, part.PackedSize)
		if err != nil {
			return Content{}, fmt.Errorf("map %s (part %s): %w", af.Name, filepath.Base(part.Path), err)
		}
		rc.NestedSources = append(rc.NestedSources, sources...)
	}

	return rc, nil
}

// slicePartSegments returns the slice of segment ranges (cloned and trimmed) covering
// [dataOffset, dataOffset+length-1] within a part file represented by ordered segments.
// Assumes each segment's Start/End offsets are relative to the segment itself starting at 0
// and that segments are contiguous in the original order. Returns covered bytes actually found.
func slicePartSegments(segments []*metapb.SegmentData, dataOffset int64, length int64) ([]*metapb.SegmentData, int64, error) {
	if length <= 0 {
		return nil, 0, nil
	}
	if dataOffset < 0 {
		return nil, 0, errors.NewNonRetryableError("negative dataOffset", nil)
	}

	targetStart := dataOffset
	targetEnd := dataOffset + length - 1
	var covered int64
	out := []*metapb.SegmentData{}

	// cumulative absolute position inside the part file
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
		// If segment starts after target range ends, we can stop.
		if segAbsStart > targetEnd {
			break
		}

		overlapStart := max(segAbsStart, targetStart)
		overlapEnd := min(segAbsEnd, targetEnd)
		if overlapEnd >= overlapStart {
			// Translate back to segment-relative offsets.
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
			if overlapEnd == targetEnd { // done
				break
			}
		}
		absPos += segSize
	}

	return out, covered, nil
}
