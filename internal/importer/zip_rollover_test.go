package importer

import (
	"archive/zip"
	"bytes"
	"fmt"
	"testing"

	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
	"github.com/stretchr/testify/require"
)

// oldStyleVolumes splits data over n volumes: .rar, .r00 … .r99, .s00 …
func oldStyleVolumes(base, name string, data []byte, n int) []zipEntry {
	var vols []zipEntry
	size := len(data)/n + 1
	for i := range n {
		chunk := data[i*size : min((i+1)*size, len(data))]
		mainFlags, fileFlags, endFlags := uint16(0x0001), uint16(0), uint16(0x4000)
		ext := ".rar"
		if i == 0 {
			mainFlags |= 0x0100
		} else {
			fileFlags |= 0x01
			ext = fmt.Sprintf(".%c%02d", 'r'+(i-1)/100, (i-1)%100)
		}
		if i < n-1 {
			fileFlags |= 0x02
			endFlags |= 0x0001
		}
		v := bytes.NewBufferString(rar4Magic)
		rar4Block(v, 0x73, mainFlags, make([]byte, 6))
		rar4File(v, name, chunk, len(data), fileFlags)
		rar4Block(v, 0x7b, endFlags, nil)
		vols = append(vols, zipEntry{name: base + ext, data: v.Bytes()})
	}
	return vols
}

func TestImportBattery_OldStyleVolumeNumbering(t *testing.T) {
	var payload []byte
	for i := range 40_000 {
		payload = fmt.Appendf(payload, "%015d\n", i)
	}
	vols := oldStyleVolumes("aa0202", "movie.avi", payload, 130)
	var zips []zipEntry
	for i, v := range vols {
		zips = append(zips, zipEntry{name: fmt.Sprintf("aa0202%03d.zip", i), data: buildZip(t,
			zipEntry{"file_id.diz", bytes.Repeat([]byte("diz "), 50), zip.Deflate}, zipEntry{v.name, v.data, zip.Store})})
	}
	wrap := func(members []zipEntry) []zipEntry {
		return []zipEntry{{name: "release.rar", data: storedRar4(members...)}}
	}
	for layout, files := range map[string][]zipEntry{
		"rar in rar": wrap(vols), "zips in rar": wrap(zips), "rar in nzb": vols, "zips in nzb": zips,
	} {
		t.Run(layout, func(t *testing.T) {
			env := newBatteryEnv(t)
			var posted []nzbbuild.File
			content := map[string][]byte{}
			for _, f := range files {
				segs := env.registerContent(f.name, f.data, archivePartSize, 1.0, nil)
				for i, s := range segs {
					content[s.ID] = f.data[i*archivePartSize : min((i+1)*archivePartSize, len(f.data))]
				}
				posted = append(posted, nzbbuild.File{Subject: f.name, Segments: segs})
			}
			_, _, err := env.runImport(nzbbuild.Build(posted...), "release")
			require.NoError(t, err)
			names := env.listDir("/release")
			require.Len(t, names, 1)
			var got []byte
			for _, s := range env.readMeta("/release/" + names[0]).SegmentData {
				got = append(got, content[s.Id][s.StartOffset:s.EndOffset+1]...)
			}
			require.True(t, bytes.Equal(payload, got), "volumes must be joined in order")
		})
	}
}
