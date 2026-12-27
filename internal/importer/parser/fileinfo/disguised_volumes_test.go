package fileinfo

import (
	"fmt"
	"testing"

	"github.com/javi11/nntppool/v5"
	"github.com/javi11/nzbparser"
)

// RAR volumes posted as name.partNNN.jpg must get their .rar extension back, or
// every volume is grouped as an archive of its own.
func TestGetFileInfosRestoresDisguisedRarVolumes(t *testing.T) {
	file := func(name string, data []byte) *NzbFileWithFirstSegment {
		return &NzbFileWithFirstSegment{
			NzbFile:   &nzbparser.NzbFile{Filename: name},
			Headers:   &nntppool.YEncMeta{FileName: name, FileSize: 1024},
			First16KB: data,
		}
	}
	var files []*NzbFileWithFirstSegment
	var want []string
	add := func(name string, data []byte, wantName string) {
		files = append(files, file(name, data))
		want = append(want, wantName)
	}
	for i := 1; i <= 3; i++ {
		add(fmt.Sprintf("Some.Release.2024.part%03d.jpg", i), Rar5Magic, fmt.Sprintf("Some.Release.2024.part%03d.rar", i))
	}
	// A volume whose first article is gone shows no signature; its siblings do.
	add("Some.Release.2024.part004.jpg", nil, "Some.Release.2024.part004.rar")
	// Real pictures keep their name.
	add("Other.Photos.2024.part001.jpg", []byte{0xFF, 0xD8, 0xFF}, "Other.Photos.2024.part001.jpg")
	add("Some.Release.2024.jpg", []byte{0xFF, 0xD8, 0xFF}, "Some.Release.2024.jpg")

	for i, info := range GetFileInfos(files, nil, "Some.Release.2024.nzb") {
		if info.Filename != want[i] {
			t.Errorf("Filename = %q, want %q", info.Filename, want[i])
		}
		if wantRar := IsRarFile(want[i]); info.IsRar != wantRar {
			t.Errorf("%s: IsRar = %v, want %v", want[i], info.IsRar, wantRar)
		}
	}
}
