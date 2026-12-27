package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/javi11/nzbparser"

	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/importer/archive"
	"github.com/kipsilabs/altmount/internal/importer/filesystem"
	"github.com/kipsilabs/altmount/internal/importer/multifile"
	"github.com/kipsilabs/altmount/internal/importer/parser"
	"github.com/kipsilabs/altmount/internal/importer/parser/fileinfo"
	"github.com/kipsilabs/altmount/internal/importer/validation"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

type importAttempt func(ctx context.Context) (string, []string, error)

// importWithPartialFallback runs an import, and if a RAR set in it is incomplete,
// tries to import just the intact files. If that is refused, the outcome is the
// same as without import.allow_partial_archives.
func (proc *Processor) importWithPartialFallback(ctx context.Context, repair bool, attempt importAttempt) (string, []string, error) {
	// A PAR2 repair would restore the whole release, so let it go first: then only
	// a release that fails for good is tried.
	first := &archive.PartialImport{Strict: !repair}
	result, written, err := attempt(archive.WithPartialImport(ctx, first))
	if err == nil || !first.Incomplete() || ctx.Err() != nil || errors.Is(err, ErrDeferredForRepair) {
		return result, written, err
	}
	proc.discardWritten(ctx, written)

	partial := &archive.PartialImport{Active: true, Verify: proc.dropDamaged}
	partialResult, partialWritten, partialErr := attempt(archive.WithPartialImport(ctx, partial))
	if partialErr == nil || ctx.Err() != nil {
		return partialResult, partialWritten, partialErr
	}
	proc.discardWritten(ctx, partialWritten)
	slog.InfoContext(ctx, "Not importing part of an incomplete release", "reason", partialErr)

	if first.Strict {
		if result, written, err = attempt(ctx); err == nil {
			return result, written, nil
		}
	}
	return result, written, fmt.Errorf("%w (partial import not possible: %v)", err, partialErr)
}

// discardWritten removes what a failed attempt wrote before the next one starts.
// Folders stay, as the next attempt uses the same ones.
func (proc *Processor) discardWritten(ctx context.Context, written []string) {
	for _, path := range written {
		if strings.HasPrefix(path, "DIR:") {
			continue
		}
		if err := proc.metadataService.DeleteFileMetadata(ctx, path); err != nil {
			slog.WarnContext(ctx, "Failed to remove file of an abandoned import attempt", "path", path, "error", err)
		}
	}
}

// partialSweep finds the files that a partial import has to do without. Checking
// both ends of each is enough here: dropDamaged checks what is left in full.
func (proc *Processor) partialSweep(ctx context.Context, n *nzbparser.Nzb, cfg *config.Config) (map[int]struct{}, error) {
	partial := archive.PartialImportFrom(ctx)
	hasArchive := false
	var ids []string
	for _, f := range n.Files {
		if fileinfo.IsVideoFile(f.Filename) {
			return nil, fmt.Errorf("the release holds %q", f.Filename)
		}
		_, isVolume := archive.SetKey(f.Filename)
		hasArchive = hasArchive || isVolume || archive.IsZipName(f.Filename) || fileinfo.Is7zFile(f.Filename)
		if len(f.Segments) > 0 && !filesystem.IsPar2File(f.Filename) {
			ids = append(ids, f.Segments[0].ID, f.Segments[len(f.Segments)-1].ID)
		}
	}
	if !hasArchive {
		return nil, errors.New("it has no archive")
	}
	missing, err := proc.missingArticles(ctx, cfg, ids, n)
	if err != nil {
		return nil, err
	}
	broken := make(map[int]struct{})
	for i, f := range n.Files {
		if filesystem.IsPar2File(f.Filename) {
			continue
		}
		gone := len(f.Segments) == 0
		if !gone {
			_, first := missing[f.Segments[0].ID]
			_, last := missing[f.Segments[len(f.Segments)-1].ID]
			gone = first || last
		}
		if gone {
			broken[i] = struct{}{}
			partial.Lose(f.Filename, 0)
		}
	}
	return broken, nil
}

func (proc *Processor) missingArticles(ctx context.Context, cfg *config.Config, ids []string, n *nzbparser.Nzb) (map[string]struct{}, error) {
	var posted nzbparser.NzbFiles
	if n != nil {
		posted = n.Files
	}
	return validation.MissingArticles(ctx, proc.poolManager, ids, proc.poolManager.StatSweepConcurrency(cfg.StatConcurrency()),
		proc.validationTimeout, proc.patchIndex, releaseArticleDate(posted))
}

// noteUnparsed records files that the parser left out on its own.
func noteUnparsed(ctx context.Context, n *nzbparser.Nzb, broken map[int]struct{}, parsed *parser.ParsedNzb) {
	for i, f := range n.Files {
		if _, known := broken[i]; known || filesystem.IsPar2File(f.Filename) {
			continue
		}
		if !slices.ContainsFunc(parsed.Files, func(p parser.ParsedFile) bool { return p.OriginalIndex == i }) {
			archive.PartialImportFrom(ctx).Lose(f.Filename, 0)
		}
	}
}

// dropDamaged returns the contents that have all their articles.
func (proc *Processor) dropDamaged(ctx context.Context, contents []archive.Content) ([]archive.Content, error) {
	articles := func(c archive.Content) (ids []string) {
		sources := [][]*metapb.SegmentData{c.Segments}
		for _, s := range c.NestedSources {
			sources = append(sources, s.Segments)
		}
		for _, segments := range sources {
			for _, s := range segments {
				ids = append(ids, s.Id)
			}
		}
		return ids
	}
	var ids []string
	for _, c := range contents {
		ids = append(ids, articles(c)...)
	}
	missing, err := proc.missingArticles(ctx, proc.configGetter(), ids, nil)
	if err != nil {
		return nil, err
	}
	kept := make([]archive.Content, 0, len(contents))
	for _, c := range contents {
		if !slices.ContainsFunc(articles(c), func(id string) bool { _, gone := missing[id]; return gone }) {
			kept = append(kept, c)
		}
	}
	slog.InfoContext(ctx, "Importing only the intact files of an incomplete release", "intact_files", len(kept), "damaged_files", len(contents)-len(kept))
	return kept, nil
}

// incompleteSet reports whether the availability check left out a RAR set, or
// failed the release over one.
func incompleteSet(n *nzbparser.Nzb, broken map[int]struct{}, err error) bool {
	all := errors.Is(err, multifile.ErrNoFilesProcessed)
	for i, f := range n.Files {
		if _, gone := broken[i]; !gone && !all {
			continue
		}
		if _, ok := archive.SetKey(f.Filename); ok || archive.IsZipName(f.Filename) {
			return true
		}
	}
	return false
}
