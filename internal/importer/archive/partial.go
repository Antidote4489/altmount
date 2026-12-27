package archive

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
)

// PartialImport is the state of an import that may fall back to only the intact
// files of incomplete RAR sets. It travels in the context, and a nil one means the
// feature is off. All methods can be called concurrently and on nil.
type PartialImport struct {
	// Active imports what is intact. Otherwise the import is a normal one that
	// only notes whether a set is incomplete.
	Active bool
	// Strict fails the import at the first incomplete set instead of leaving the
	// set out, so that a partial import can be tried first.
	Strict bool
	// Verify drops the files that miss articles. Only used if Active.
	Verify func(ctx context.Context, contents []Content) ([]Content, error)
	// Loose are the names of the files that are imported as they are.
	Loose []string

	mu         sync.Mutex
	incomplete bool
	lost       []lostFile
	sets       []partialSetInfo
}

// The depth tells which archives can have come out of which: those of the NZB are
// at depth 0, the members of a RAR set at the depth of the set.
type lostFile struct {
	name  string
	depth int
}

type partialSetInfo struct {
	key   string
	depth int
	gap   bool // volumes are missing
}

type (
	partialCtxKey struct{}
	depthCtxKey   struct{}
)

func WithPartialImport(ctx context.Context, p *PartialImport) context.Context {
	return context.WithValue(ctx, partialCtxKey{}, p)
}

func PartialImportFrom(ctx context.Context) *PartialImport {
	p, _ := ctx.Value(partialCtxKey{}).(*PartialImport)
	return p
}

func withDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, depthCtxKey{}, depth)
}

// NestedDepth is the depth of a RAR set found in the archives analyzed with ctx.
func NestedDepth(ctx context.Context) int {
	if depth, ok := ctx.Value(depthCtxKey{}).(int); ok {
		return depth + 1
	}
	return 2
}

// IsActive reports whether only intact files are imported.
func (p *PartialImport) IsActive() bool { return p != nil && p.Active }

// NoteIncomplete records that a set could not be unpacked, and reports whether
// that must fail the import.
func (p *PartialImport) NoteIncomplete() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.incomplete = true
	return p.Strict || p.Active
}

// Incomplete reports whether NoteIncomplete was called.
func (p *PartialImport) Incomplete() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.incomplete
}

// AddSet records a RAR set that is unpacked as far as it is there.
func (p *PartialImport) AddSet(key string, depth int, gap bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sets = append(p.sets, partialSetInfo{key, depth, gap})
}

// Lose records a file that is left out. It does nothing unless p is active.
func (p *PartialImport) Lose(name string, depth int) {
	if !p.IsActive() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lost = append(p.lost, lostFile{name, depth})
}

func extensions(list string) map[string]bool {
	out := make(map[string]bool)
	for _, ext := range strings.Fields(list) {
		out["."+ext] = true
	}
	return out
}

// Only names on these lists may be part of a partial import. Anything else, such as
// a video, its subtitles or an obfuscated name, may mean the release is a video.
var (
	partialPayloadExt = extensions(`jpg jpeg jpe jfif png gif bmp webp tif tiff heic heif avif jxl svg psd
		cr2 cr3 nef arw dng raf orf rw2
		pdf epub mobi azw azw3 kfx djvu cbr cbz cb7 fb2 lit doc docx odt rtf xls xlsx ods csv ppt pptx odp
		mp3 flac ogg oga opus m4a m4b aac wav aif aiff wma ape`)
	partialSidecarExt = extensions(`nfo sfv diz txt md5 par2 srr url htm html xml opf json db ini log cue m3u m3u8`)
)

func partialExt(name string) (payload, known bool) {
	ext := strings.ToLower(filepath.Ext(strings.ReplaceAll(name, `\`, "/")))
	payload = partialPayloadExt[ext]
	return payload, payload || partialSidecarExt[ext]
}

// Accept decides whether the files left of an incomplete release may be imported,
// and returns those that are whole. It is all or nothing for the release, so that
// Sonarr and Radarr still see a failed download if a video may be missing. It does
// nothing unless p is active.
//
// ponytail: a video that lies entirely within missing volumes leaves no trace and
// is not noticed; an .sfv listing would tell for releases that have one.
func (p *PartialImport) Accept(ctx context.Context, contents []Content) ([]Content, error) {
	if !p.IsActive() {
		return contents, nil
	}
	for _, name := range p.Loose {
		if _, known := partialExt(name); !known {
			return nil, fmt.Errorf("the release holds %q", name)
		}
	}
	for _, c := range contents {
		if _, known := partialExt(c.Filename); !known && !c.IsDirectory {
			return nil, fmt.Errorf("the release holds %q", c.Filename)
		}
	}
	p.mu.Lock()
	lost := p.lost
	for _, f := range lost {
		if !p.lostIsHarmless(f) {
			p.mu.Unlock()
			return nil, fmt.Errorf("%q is damaged or missing", f.name)
		}
	}
	p.mu.Unlock()

	contents, err := p.Verify(ctx, contents)
	if err != nil {
		return nil, err
	}
	usable := false
	for i, c := range contents {
		payload, _ := partialExt(c.Filename)
		usable = usable || payload && !c.IsDirectory
		contents[i].PartialRelease = true
	}
	if !usable {
		return nil, errors.New("no file is intact")
	}
	return contents, nil
}

// lostIsHarmless reports whether f is known not to be, or hold, a video. What a
// lost archive held shows only in the RAR set it was a part of.
func (p *PartialImport) lostIsHarmless(f lostFile) bool {
	if _, known := partialExt(f.name); known {
		return true
	}
	key, isVolume := SetKey(f.name)
	for _, s := range p.sets {
		if s.depth > f.depth && (isVolume && s.key == key || IsZipName(f.name) && s.gap) {
			return true
		}
	}
	return false
}
