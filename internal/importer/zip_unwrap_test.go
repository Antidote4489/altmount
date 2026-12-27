package importer

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/importer/parser"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

type zipEntry struct {
	name   string
	data   []byte
	method uint16
}

func buildZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		f, err := w.CreateHeader(&zip.FileHeader{Name: e.name, Method: e.method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// chunkSegments splits data into fixed-size fake articles. The segment ID
// encodes the article's absolute start so tests can read slices back.
func chunkSegments(data []byte, size int) []*metapb.SegmentData {
	var segs []*metapb.SegmentData
	for start := 0; start < len(data); start += size {
		n := min(size, len(data)-start)
		segs = append(segs, &metapb.SegmentData{Id: fmt.Sprint(start), StartOffset: 0, EndOffset: int64(n - 1), SegmentSize: int64(n)})
	}
	return segs
}

func readSegments(t *testing.T, data []byte, segs []*metapb.SegmentData) []byte {
	t.Helper()
	var out []byte
	for _, s := range segs {
		var base int64
		fmt.Sscan(s.Id, &base)
		out = append(out, data[base+s.StartOffset:base+s.EndOffset+1]...)
	}
	return out
}

func TestUnwrapZipFiles(t *testing.T) {
	rarVol := bytes.Repeat([]byte("RARDATA-"), 900)
	r00 := bytes.Repeat([]byte("R00DATA-"), 700)
	inner := buildZip(t, zipEntry{"aa0202.r00", r00, zip.Store})
	outer := buildZip(t,
		zipEntry{"aa0202.rar", rarVol, zip.Store},
		zipEntry{"Gagball.nfo", []byte("nfo text nfo text nfo text"), zip.Deflate},
		zipEntry{"inner.zip", inner, zip.Store},
		zipEntry{"deflated.par2", rarVol, zip.Deflate}, // needs random access: skipped
	)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "aa020201.zip"), outer, 0600); err != nil {
		t.Fatal(err)
	}
	files := []parser.ParsedFile{
		{Filename: "aa020201.zip", Size: int64(len(outer)), Segments: chunkSegments(outer, 1000), Groups: []string{"g"}},
		{Filename: "aa0202.par2", IsPar2Archive: true},
	}

	got, err := unwrapZipFiles(context.Background(), func(f parser.ParsedFile) (fs.File, error) { return os.DirFS(dir).Open(f.Filename) }, files, (&config.Config{}).GetImportUnpackLimits())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"aa0202.rar": rarVol, "aa0202.r00": r00}
	if len(got) != 4 {
		t.Fatalf("got %d files, want 4 (rar, nfo, nested r00, par2)", len(got))
	}
	if nfo := got[1]; nfo.Filename != "Gagball.nfo" || nfo.Compression == nil || nfo.Size != 26 || nfo.StoredSize() == nfo.Size {
		t.Fatalf("deflated entry not mapped for unpacking on open: %+v", nfo)
	}
	for _, f := range []parser.ParsedFile{got[0], got[2]} {
		data, ok := want[f.Filename]
		if !ok {
			t.Fatalf("unexpected entry %q", f.Filename)
		}
		if !f.IsRarArchive || f.Size != int64(len(data)) || f.Groups[0] != "g" {
			t.Fatalf("%s: rar=%v size=%d groups=%v", f.Filename, f.IsRarArchive, f.Size, f.Groups)
		}
		if !bytes.Equal(readSegments(t, outer, f.Segments), data) {
			t.Fatalf("%s: sliced segments do not yield entry bytes", f.Filename)
		}
	}
	if got[3].Filename != "aa0202.par2" {
		t.Fatalf("non-zip file not passed through: %q", got[3].Filename)
	}

	p := parser.NewParser(nil, nil)
	parsed := &parser.ParsedNzb{Files: got, Type: parser.NzbTypeMultiFile}
	p.Reclassify(parsed)
	if parsed.Type != parser.NzbTypeRarArchive {
		t.Fatalf("type = %s, want rar_archive", parsed.Type)
	}
}

func TestUnwrapZipFilesKeepsUnusableZip(t *testing.T) {
	deflated := buildZip(t, zipEntry{"movie.iso", bytes.Repeat([]byte("x"), 5000), zip.Deflate},
		zipEntry{"cover.pdf", []byte("must not be imported in place of the movie"), zip.Store})
	dir := t.TempDir()
	for name, data := range map[string][]byte{"deflated.zip": deflated, "broken.zip": []byte("not a zip")} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	files := []parser.ParsedFile{
		{Filename: "deflated.zip", Size: int64(len(deflated)), Segments: chunkSegments(deflated, 1000)},
		{Filename: "broken.zip", Size: 9, Segments: chunkSegments([]byte("not a zip"), 1000)},
		{Filename: "book.epub", FirstSegmentBytes: zipMagic},
	}
	got, err := unwrapZipFiles(context.Background(), func(f parser.ParsedFile) (fs.File, error) { return os.DirFS(dir).Open(f.Filename) }, files, (&config.Config{}).GetImportUnpackLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Filename != "deflated.zip" || got[1].Filename != "broken.zip" || got[2].Filename != "book.epub" {
		t.Fatalf("files changed: %+v", got)
	}
}
