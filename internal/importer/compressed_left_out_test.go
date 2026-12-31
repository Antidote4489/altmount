package importer

import (
	"archive/zip"
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
)

// A compressed video that is too large to unpack must not take the other files of
// its archive with it, except for an ARR, which has to look for another release.
func TestImportBattery_CompressedVideoIsLeftOut(t *testing.T) {
	pics := []zipEntry{
		{name: "Pack/a.jpg", data: bytes.Repeat([]byte("a"), 5000)},
		{name: "Pack/b.jpg", data: bytes.Repeat([]byte("b"), 5000)},
	}
	clip := zipEntry{name: "Pack/clip.mp4", data: bytes.Repeat([]byte("clip"), 2000)}
	movie := zipEntry{name: "Pack/movie.mp4", data: bytes.Repeat([]byte("movie"), 12000), method: zip.Deflate}
	nfo := zipEntry{name: "Pack/movie.nfo", data: []byte("info")}
	volumes := func(members ...zipEntry) []zipEntry {
		return rar4Volumes(func(i int) string { return fmt.Sprintf("x.part%02d.rar", i+1) }, 9000, members...)
	}
	tv, own, id := "tv", "packs", "SABnzbd_nzo_1"

	for _, tc := range []struct {
		name                 string
		files                []zipEntry
		category, downloadID *string
		want                 []string // nil: the import must fail
	}{
		{name: "by hand", files: volumes(pics[0], movie, clip, pics[1]), want: []string{"a.jpg", "b.jpg", "clip.mp4"}},
		{name: "own category of a download client", files: volumes(pics[0], movie), category: &own, downloadID: &id, want: []string{"a.jpg"}},
		{name: "by hand into an arr category", files: volumes(pics[0], movie), category: &tv, want: []string{"a.jpg"}},
		{name: "arr", files: volumes(pics[0], movie), category: &tv, downloadID: &id},
		{name: "only a sidecar remains", files: volumes(nfo, movie)},
		{name: "rar in rar", files: []zipEntry{{name: "o.rar", data: storedRar4(volumes(pics[0], movie, pics[1])...)}}, want: []string{"a.jpg", "b.jpg"}},
		{name: "zip", files: []zipEntry{{name: "x.zip", data: buildZip(t, pics[0], movie, pics[1])}}, want: []string{"a.jpg", "b.jpg"}},
		{name: "zip for an arr", files: []zipEntry{{name: "x.zip", data: buildZip(t, pics[0], movie)}}, category: &tv, downloadID: &id},
		{name: "zip in rar", files: []zipEntry{{name: "o.rar", data: storedRar4(zipEntry{name: "x.zip", data: buildZip(t, pics[0], movie)})}}, want: []string{"a.jpg"}},
		{name: "zip with only a sidecar", files: []zipEntry{{name: "x.zip", data: buildZip(t, nfo, movie)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newBatteryEnv(t)
			env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".jpg", ".nfo")
			env.cfg.Import.RenameToNzbName = new(bool)
			env.cfg.Import.MaxUnpackVideoSizeMB = new(int)
			var posted []nzbbuild.File
			for _, f := range tc.files {
				posted = append(posted, nzbbuild.File{Subject: f.name, Segments: env.registerContent(f.name, f.data, 1000, 1.0, nil)})
			}
			path := nzbbuild.WriteTemp(t, nzbbuild.Build(posted...), "release")
			_, written, err := env.proc.ProcessNzbFile(t.Context(), path, filepath.Dir(path), 1, nil, nil, nil, tc.category, nil, tc.downloadID)
			note := env.proc.takeImportNote(1)
			if tc.want == nil {
				require.Error(t, err)
				require.Nil(t, note)
				return
			}
			require.NoError(t, err)
			var got []string
			for _, p := range filePaths(written) {
				got = append(got, filepath.Base(p))
			}
			require.ElementsMatch(t, tc.want, got)
			require.NotNil(t, note)
			require.Contains(t, *note, "movie.mp4")
		})
	}
}

func TestIsArrCategory(t *testing.T) {
	cfg := &config.Config{}
	cfg.SABnzbd.Categories = []config.SABnzbdCategory{{Name: "shows", Type: "sonarr"}, {Name: "packs"}}
	cfg.Arrs.RadarrInstances = []config.ArrsInstanceConfig{{Category: "films"}, {}}
	for category, want := range map[string]bool{"tv": true, "Shows": true, "films": true, "packs": false, "other": false} {
		require.Equal(t, want, cfg.IsArrCategory(category), category)
	}
}
