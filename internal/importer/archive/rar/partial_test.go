package rar

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/javi11/nntppool/v5"
	"github.com/javi11/rardecode/v2"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/importer/archive"
)

const nestedNzb = "../../testdata/nested_nzb"

func testProcessor() *rarProcessor {
	return &rarProcessor{log: slog.Default(), configGetter: func() *config.Config { return &config.Config{} }}
}

func partialCtx() context.Context {
	return archive.WithPartialImport(context.Background(), &archive.PartialImport{Active: true})
}

// failingFS fails reads that reach the given offset of a file.
type failingFS struct {
	fs.FS
	name string
	from int64
}

type failingFile struct {
	*bytes.Reader
	fs.File
	from int64
}

func (f failingFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil || name != f.name {
		return file, err
	}
	data, err := fs.ReadFile(f.FS, name)
	return failingFile{bytes.NewReader(data), file, f.from}, err
}

func (f failingFile) Read(p []byte) (int, error) {
	pos, _ := f.Seek(0, 1)
	if pos+int64(len(p)) > f.from {
		return 0, nntppool.ErrArticleNotFound
	}
	return f.Reader.Read(p)
}

func (f failingFile) Close() error { return f.File.Close() }

func TestReadCompressionsSplitMember(t *testing.T) {
	fsys := os.DirFS(nestedNzb)
	files, err := rardecode.ListArchiveInfo("multi.part1.rar", rardecode.FileSystem(fsys))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Len(t, files[0].Parts, 3)
	rh := testProcessor()

	// The checksum of the whole file is in the header of its last part.
	comps, errs := rh.readCompressions(context.Background(), fsys, files, 2)
	require.Empty(t, errs)
	var packed []byte
	for _, p := range files[0].Parts {
		vol, err := fs.ReadFile(fsys, p.Path)
		require.NoError(t, err)
		packed = append(packed, vol[p.DataOffset:p.DataOffset+p.PackedSize]...)
	}
	err = compressed.Decode(comps[keyOf(files[0])], files[0].TotalUnpackedSize, bytes.NewReader(packed), io.Discard)
	require.NoError(t, err)

	// A header that could not be downloaded is not an unsupported file.
	_, _, err = rh.listMembers(context.Background(), failingFS{fsys, "multi.part3.rar", 0}, nil, files, 2)
	require.ErrorIs(t, err, nntppool.ErrArticleNotFound)
	require.NotErrorIs(t, err, compressed.ErrUnsupported)
}

// RAR5 sets, whose volumes carry numbers, list past missing volumes as well.
func TestPartialSetRar5(t *testing.T) {
	names := []string{"multi.part1.rar", "multi.part2.rar", "multi.part3.rar"}
	for gone := range names {
		t.Run("without "+names[gone], func(t *testing.T) {
			fsys := fstest.MapFS{}
			var present []string
			for i, name := range names {
				if i != gone {
					data, err := os.ReadFile(nestedNzb + "/" + name)
					require.NoError(t, err)
					fsys[name] = &fstest.MapFile{Data: data}
					present = append(present, name)
				}
			}
			rh := testProcessor()
			set, err := rh.newPartialSet(partialCtx(), fsys, present, 1, 2)
			require.NoError(t, err)
			require.NotNil(t, set)
			if gone < 2 {
				require.Contains(t, set.orphans, "release.nzb")
			}
			files, err := rardecode.ListArchiveInfo(set.first, rardecode.FileSystem(set))
			require.NoError(t, err)
			kept, _, err := rh.listMembers(context.Background(), set, set, files, 2)
			require.NoError(t, err)
			require.Empty(t, kept, "its only file is damaged")
		})
	}
}

// A compressed file that is split over volumes is kept if all its parts are there.
func TestPartialSetKeepsWholeCompressedFile(t *testing.T) {
	names := []string{"multi.part1.rar", "multi.part2.rar", "multi.part3.rar"}
	rh := testProcessor()
	set, err := rh.newPartialSet(partialCtx(), os.DirFS(nestedNzb), names, 1, 2)
	require.NoError(t, err)
	files, err := rardecode.ListArchiveInfo(set.first, rardecode.FileSystem(set))
	require.NoError(t, err)
	kept, compressions, err := rh.listMembers(context.Background(), set, set, files, 2)
	require.NoError(t, err)
	require.Len(t, kept, 1)
	require.True(t, kept[0].Compressed)
	require.NotNil(t, compressions[keyOf(kept[0])])
}

func TestPartialSetOnlyWhenActive(t *testing.T) {
	for _, run := range []*archive.PartialImport{nil, {Strict: true}} {
		ctx := archive.WithPartialImport(context.Background(), run)
		set, err := testProcessor().newPartialSet(ctx, os.DirFS(nestedNzb), []string{"multi.part1.rar"}, 1, 1)
		require.NoError(t, err)
		require.Nil(t, set)
	}
}

// rardecode joins parts by name, so parts of two files must not pass for one.
func TestIsIntact(t *testing.T) {
	part := func(vol string, n int64) rardecode.FilePartInfo {
		return rardecode.FilePartInfo{Path: vol, PackedSize: n}
	}
	for name, tc := range map[string]struct {
		size      int64
		encrypted bool
		parts     []rardecode.FilePartInfo
		want      bool
	}{
		"whole":                      {20, false, []rardecode.FilePartInfo{part("x.r00", 10), part("x.r01", 10)}, true},
		"gap of the right size":      {20, false, []rardecode.FilePartInfo{part("x.r00", 10), part("x.r02", 10)}, false},
		"short":                      {21, false, []rardecode.FilePartInfo{part("x.r00", 10), part("x.r01", 10)}, false},
		"two files of the same name": {10, false, []rardecode.FilePartInfo{part("x.r00", 10), part("x.r01", 10)}, false},
		"padding":                    {20, true, []rardecode.FilePartInfo{part("x.r00", 32)}, true},
		"padding without cipher":     {20, false, []rardecode.FilePartInfo{part("x.r00", 32)}, false},
	} {
		af := rardecode.ArchiveFileInfo{Name: "a.pdf", TotalUnpackedSize: tc.size, AnyEncrypted: tc.encrypted, Parts: tc.parts}
		for _, p := range tc.parts {
			af.TotalPackedSize += p.PackedSize
		}
		got, err := (&partialSet{}).isIntact(af, nil)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, name)
	}
}

func TestContinuedFileRejectsGarbage(t *testing.T) {
	data, err := os.ReadFile(nestedNzb + "/multi.part2.rar")
	require.NoError(t, err)
	name, err := compressed.ContinuedFile(data)
	require.NoError(t, err)
	require.Equal(t, "release.nzb", name)
	for i := range 100 { // truncated or damaged: an error or a result, never a panic
		_, _ = compressed.ContinuedFile(data[:i])
		bad := bytes.Clone(data[:200])
		bad[i] ^= 0xff
		_, _ = compressed.ContinuedFile(bad)
	}
	_, err = compressed.ContinuedFile([]byte(strings.Repeat("x", 100)))
	require.Error(t, err)
}
