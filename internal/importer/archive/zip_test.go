package archive

import (
	"archive/zip"
	"bytes"
	"context"
	"testing"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

func storedZip(t *testing.T, entries map[string][]byte, deflate ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	write := func(name string, data []byte, method uint16) {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range entries {
		write(name, data, zip.Store)
	}
	for _, name := range deflate {
		write(name, []byte("compressible compressible compressible"), zip.Deflate)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestListZipEntriesNestedAndAdapter(t *testing.T) {
	media := bytes.Repeat([]byte("MKV!"), 3000)
	inner := storedZip(t, map[string][]byte{"movie.mkv": media})
	outer := storedZip(t, map[string][]byte{"../../sub/inner.zip": inner}, "info.nfo")

	// Read through the ReadSeeker adapter, as the RAR/7z path does.
	entries, skipped, err := ListZipEntries(context.Background(), &seekReaderAt{rs: bytes.NewReader(outer)}, int64(len(outer)), (&config.Config{}).GetImportUnpackLimits())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(entries) != 2 {
		t.Fatalf("entries=%+v skipped=%d", entries, skipped)
	}
	e := entries[0]
	if e.Name != "sub/movie.mkv" {
		t.Fatalf("name = %q, want traversal stripped and nested dir kept", e.Name)
	}
	if !bytes.Equal(outer[e.Offset:e.Offset+e.Size], media) {
		t.Fatal("nested entry offset is not absolute within the outer zip")
	}
	nfo := entries[1]
	if nfo.Name != "info.nfo" || nfo.Compression == nil {
		t.Fatalf("deflated entry = %+v, want it marked for unpacking on open", nfo)
	}
	var data bytes.Buffer
	err = compressed.Decode(nfo.Compression, nfo.Size, bytes.NewReader(outer[nfo.Offset:nfo.Offset+nfo.PackedSize]), &data)
	if err != nil || int64(data.Len()) != nfo.Size {
		t.Fatalf("unpacked %d bytes, err %v", data.Len(), err)
	}
}

func TestZipEntriesToContents(t *testing.T) {
	segs := []*metapb.SegmentData{
		{Id: "a", StartOffset: 0, EndOffset: 99, SegmentSize: 100},
		{Id: "b", StartOffset: 0, EndOffset: 99, SegmentSize: 100},
	}
	entries := []ZipEntry{{Name: "dir/x.mkv", Offset: 90, Size: 20, PackedSize: 20}}

	plain, err := ZipEntriesToContents(Content{InternalPath: "Release/x.zip", Size: 200, Segments: segs}, entries)
	if err != nil {
		t.Fatal(err)
	}
	p := plain[0]
	if p.InternalPath != "Release/dir/x.mkv" || p.Filename != "x.mkv" || len(p.Segments) != 2 ||
		p.Segments[0].StartOffset != 90 || p.Segments[1].EndOffset != 9 {
		t.Fatalf("plain mapping wrong: %+v segs=%+v", p, p.Segments)
	}

	enc, err := ZipEntriesToContents(Content{Filename: "x.zip", Size: 200, Segments: segs, AesKey: []byte("k"), AesIV: []byte("iv")}, entries)
	if err != nil {
		t.Fatal(err)
	}
	ns := enc[0].NestedSources
	if len(enc[0].Segments) != 0 || len(ns) != 1 || ns[0].InnerOffset != 90 || ns[0].InnerLength != 20 || ns[0].InnerVolumeSize != 200 {
		t.Fatalf("AES mapping wrong: %+v", enc[0])
	}

	if _, err := ZipEntriesToContents(Content{Size: 200, Segments: segs[:1]}, entries); err == nil {
		t.Fatal("expected error when segments do not cover the entry")
	}
}

func TestExpandNestedArchivesStopsAtMaxDepth(t *testing.T) {
	rounds := 0
	endless := func(_ context.Context, contents []Content) (extracted, rest []Content) {
		rounds++
		return contents, nil
	}
	got, err := ExpandNestedArchives(context.Background(), []Content{{Filename: "again.rar"}}, nil, 1, 0, (&config.Config{}).GetImportUnpackLimits(), endless)
	if err != nil {
		t.Fatal(err)
	}
	if rounds != 5 || len(got) != 1 {
		t.Fatalf("rounds = %d, contents = %d; want 5 rounds and the archive kept", rounds, len(got))
	}
}
