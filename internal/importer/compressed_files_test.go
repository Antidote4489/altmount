package importer

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/nzbfilesystem"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
	"github.com/kipsilabs/altmount/internal/utils"
)

type discardTracker struct{}

func (discardTracker) Add(_, _, _, _, _ string, _ int64) string { return "test" }
func (discardTracker) UpdateProgress(string, int64)             {}
func (discardTracker) UpdateDownloadProgress(string, int64)     {}
func (discardTracker) UpdateCurrentOffset(string, int64)        {}
func (discardTracker) UpdateBufferedOffset(string, int64)       {}
func (discardTracker) Remove(string)                            {}
func (discardTracker) IncArticlesDownloaded()                   {}
func (discardTracker) IncArticlesPosted()                       {}

// openImported opens an imported file the way WebDAV and FUSE do.
func openImported(t *testing.T, env *batteryEnv, ctx context.Context, path string) afero.File {
	t.Helper()
	mrf := nzbfilesystem.NewMetadataRemoteFile(env.svc, nil, nil, nil, processorTestPoolManager{client: env.client},
		func() *config.Config { return env.cfg }, discardTracker{}, nil)
	mrf.SetUnpacker(compressed.Decode, env.configDir)
	ok, f, err := mrf.OpenFile(ctx, path)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(func() { f.Close() })
	return f
}

// Compressed members of RAR and zip archives import with their unpacked size and
// read back unpacked, however the archives are nested.
func TestImportBattery_CompressedMembers(t *testing.T) {
	const html = "LibarchiveAddingTest.html"
	rar4 := loadFixture(t, "rar4_compressed.rar") // method 0x33 (-m3), RAR 2.9 decoder
	unpackedRar := func() []byte {
		env := newBatteryEnv(t)
		env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".html")
		segs := env.registerContent("plain", rar4, 1000, 1.0, nil)
		_, _, err := env.runImport(nzbbuild.Build(nzbbuild.File{Subject: "a.rar", Segments: segs}), "plain")
		require.NoError(t, err)
		data, err := io.ReadAll(openImported(t, env, context.Background(), "/plain/"+html))
		require.NoError(t, err)
		return data
	}()
	require.Len(t, unpackedRar, 20111)
	require.EqualValues(t, 0x5e05a663, crc32.ChecksumIEEE(unpackedRar)) // as listed by lsar

	book := []byte(strings.Repeat("a deflated ebook page. ", 4000))
	bookZip := buildZip(t, zipEntry{"book.epub", book, zip.Deflate}, zipEntry{"cover.pdf", book[:5000], zip.Deflate})
	other := []byte(strings.Repeat("another deflated book. ", 3000))
	siblings := storedRar4(
		zipEntry{name: "CD1.zip", data: buildZip(t, zipEntry{"book.epub", book, zip.Deflate})},
		zipEntry{name: "CD2.zip", data: buildZip(t, zipEntry{"book.epub", other, zip.Deflate})})
	for name, tc := range map[string]struct {
		file zipEntry
		want map[string][]byte
	}{
		"rar in rar":        {zipEntry{name: "a.rar", data: storedRar4(zipEntry{name: "inner.rar", data: rar4})}, map[string][]byte{html: unpackedRar}},
		"rar in zip in rar": {zipEntry{name: "a.rar", data: storedRar4(zipEntry{name: "x.zip", data: buildZip(t, zipEntry{"inner.rar", rar4, zip.Store})})}, map[string][]byte{html: unpackedRar}},
		"zip":               {zipEntry{name: "a.zip", data: bookZip}, map[string][]byte{"book.epub": book, "cover.pdf": book[:5000]}},
		"zip in 7z":         {zipEntry{name: "a.7z", data: loadFixture(t, "7z_single/deflated_zip.7z")}, map[string][]byte{"book.epub": book, "cover.pdf": book[:5000]}},
		"zip with one file": {zipEntry{name: "a.zip", data: buildZip(t, zipEntry{"book.epub", book, zip.Deflate})}, map[string][]byte{"book.epub": book}},
		"sibling zips":      {zipEntry{name: "a.rar", data: siblings}, map[string][]byte{"book.epub": book, "book_1.epub": other}},
		"zip in rar":        {zipEntry{name: "a.rar", data: storedRar4(zipEntry{name: "x.zip", data: bookZip})}, map[string][]byte{"book.epub": book, "cover.pdf": book[:5000]}},
	} {
		t.Run(name, func(t *testing.T) {
			env := newBatteryEnv(t)
			env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".html")
			env.cfg.Import.RenameToNzbName = new(bool)
			segs := env.registerContent(strings.ReplaceAll(name, " ", "-"), tc.file.data, 1000, 1.0, nil)
			_, written, err := env.runImport(nzbbuild.Build(nzbbuild.File{Subject: tc.file.name, Segments: segs}), "release")
			require.NoError(t, err)
			paths := map[string]string{}
			for _, p := range filePaths(written) {
				paths[filepath.Base(p)] = p
			}
			for _, n := range env.listDir("/release") {
				paths[n] = "/release/" + n
			}
			for file, want := range tc.want {
				// A Range header is about the unpacked file, not the packed bytes.
				// First, so that it is not served from the cache.
				mid := make([]byte, 100)
				ranged := openImported(t, env, context.WithValue(context.Background(), utils.RangeKey, "bytes=4000-4099"), paths[file])
				_, err = ranged.ReadAt(mid, 4000)
				require.NoError(t, err)
				require.Equal(t, want[4000:4100], mid)

				f := openImported(t, env, context.Background(), paths[file])
				info, err := f.Stat()
				require.NoError(t, err)
				require.EqualValues(t, len(want), info.Size())

				got, err := io.ReadAll(f)
				require.NoError(t, err)
				require.True(t, bytes.Equal(want, got), file)

				_, err = f.Seek(-10, io.SeekEnd)
				require.NoError(t, err)
				tail, err := io.ReadAll(f)
				require.NoError(t, err)
				require.Equal(t, want[len(want)-10:], tail)
				_, err = f.ReadAt(mid, 1500)
				require.NoError(t, err)
				require.Equal(t, want[1500:1600], mid)

				require.NoError(t, f.Close())
				_, err = f.Read(mid)
				require.Error(t, err)
			}
		})
	}
}

// RAR sets directly inside a 7z, plain or password-protected: a compressed one and
// a stored one split over two volumes.
func TestImportBattery_RarsInSevenZip(t *testing.T) {
	var stored []byte
	for i := range 500 {
		stored = fmt.Appendf(stored, "%07d\n", i)
	}
	for fixture, password := range map[string]string{"rars.7z": "", "rars_encrypted.7z": "fixture"} {
		t.Run(fixture, func(t *testing.T) {
			env := newBatteryEnv(t)
			env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".html")
			env.cfg.Import.RenameToNzbName = new(bool)
			segs := env.registerContent(fixture, loadFixture(t, "7z_single/"+fixture), 1000, 1.0, nil)
			nzb := nzbbuild.Build(nzbbuild.File{Subject: "a.7z", Segments: segs})
			if password != "" {
				nzb.Meta = map[string]string{"password": password}
			}
			_, _, err := env.runImport(nzb, "release")
			require.NoError(t, err)

			got, err := io.ReadAll(openImported(t, env, context.Background(), "/release/stored.pdf"))
			require.NoError(t, err)
			require.True(t, bytes.Equal(stored, got))
			got, err = io.ReadAll(openImported(t, env, context.Background(), "/release/LibarchiveAddingTest.html"))
			require.NoError(t, err)
			require.Len(t, got, 20111)
			require.EqualValues(t, 0x5e05a663, crc32.ChecksumIEEE(got))
		})
	}
}
