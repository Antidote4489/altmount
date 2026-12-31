package importer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"hash/crc32"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kipsilabs/altmount/internal/importer/archive"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
	"github.com/stretchr/testify/require"
)

// rar4Block appends one RAR4 header block.
func rar4Block(out *bytes.Buffer, kind byte, flags uint16, body []byte) {
	h := []byte{kind}
	h = binary.LittleEndian.AppendUint16(h, flags)
	h = binary.LittleEndian.AppendUint16(h, uint16(7+len(body)))
	h = append(h, body...)
	_ = binary.Write(out, binary.LittleEndian, uint16(crc32.ChecksumIEEE(h)))
	out.Write(h)
}

// rar4File appends an uncompressed member, or one volume's share of it.
func rar4File(out *bytes.Buffer, name string, data []byte, totalSize int, flags uint16) {
	rar4Member(out, name, data, totalSize, flags, 0x30)
}

func rar4Member(out *bytes.Buffer, name string, data []byte, totalSize int, flags uint16, method byte) {
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	b = binary.LittleEndian.AppendUint32(b, uint32(totalSize))
	b = append(b, 3)
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(data))
	b = binary.LittleEndian.AppendUint32(b, 0)
	b = append(b, 20, method)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name)))
	b = binary.LittleEndian.AppendUint32(b, 0)
	b = append(b, name...)
	rar4Block(out, 0x74, 0x8000|flags, b)
	out.Write(data)
}

const rar4Magic = "Rar!\x1a\x07\x00"

// storedRar4 builds a single-volume RAR4 archive with uncompressed members.
func storedRar4(entries ...zipEntry) []byte {
	out := bytes.NewBufferString(rar4Magic)
	rar4Block(out, 0x73, 0, make([]byte, 6))
	for _, e := range entries {
		rar4File(out, e.name, e.data, len(e.data), 0)
	}
	rar4Block(out, 0x7b, 0x4000, nil)
	return out.Bytes()
}

// storedRar4Volumes builds base.rar + base.r00 holding one file split in two.
func storedRar4Volumes(base, name string, first, second []byte) []zipEntry {
	total := len(first) + len(second)
	v1 := bytes.NewBufferString(rar4Magic)
	rar4Block(v1, 0x73, 0x0101, make([]byte, 6)) // volume, first volume
	rar4File(v1, name, first, total, 0x02)       // continues in next volume
	rar4Block(v1, 0x7b, 0x4001, nil)
	v2 := bytes.NewBufferString(rar4Magic)
	rar4Block(v2, 0x73, 0x0001, make([]byte, 6))
	rar4File(v2, name, second, total, 0x01) // continued from previous volume
	rar4Block(v2, 0x7b, 0x4000, nil)
	return []zipEntry{{name: base + ".rar", data: v1.Bytes()}, {name: base + ".r00", data: v2.Bytes()}}
}

// zippedRarVolumes wraps each volume of the rar_multi fixture in its own zip.
func zippedRarVolumes(t *testing.T) []zipEntry {
	t.Helper()
	var zips []zipEntry
	for _, n := range []string{"01", "02"} {
		vol := loadFixture(t, filepath.Join("rar_multi", "archive.part"+n+".rar"))
		zips = append(zips, zipEntry{name: "aa0202" + n + ".zip", data: buildZip(t,
			zipEntry{"file_id.diz", bytes.Repeat([]byte("diz "), 50), zip.Deflate},
			zipEntry{"archive.part" + n + ".rar", vol, zip.Store},
		)})
	}
	return zips
}

// RAR → one zip per volume → RAR set → payload: the payload must be mounted,
// not the zips and not the inner volumes.
func TestImportBattery_ZippedRarVolumesInsideRar(t *testing.T) {
	env := newBatteryEnv(t)
	env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".zip")
	segs := env.registerContent("rar-zip-rar", storedRar4(zippedRarVolumes(t)...), archivePartSize, 1.0, nil)

	_, _, err := env.runImport(nzbbuild.Build(nzbbuild.File{Subject: "release.rar", Segments: segs}), "release")
	require.NoError(t, err)
	require.Len(t, env.listDir("/release"), 1)
	assertInnerFile(t, env, "/release", loadManifest(t, "rar_multi"))
}

// Archives are unpacked until none are left: RAR → RAR → RAR → zips → RAR set.
func TestImportBattery_DeeplyNestedArchives(t *testing.T) {
	env := newBatteryEnv(t)
	inner := storedRar4(zippedRarVolumes(t)...)
	middle := storedRar4(zipEntry{name: "inner.rar", data: inner})
	outer := storedRar4(
		zipEntry{name: "middle.rar", data: middle},
	)
	segs := env.registerContent("deep", outer, archivePartSize, 1.0, nil)

	_, _, err := env.runImport(nzbbuild.Build(nzbbuild.File{Subject: "release.rar", Segments: segs}), "release")
	require.NoError(t, err)
	require.Len(t, env.listDir("/release"), 1)
	assertInnerFile(t, env, "/release", loadManifest(t, "rar_multi"))
}

// One broken set must not keep its siblings packed, and equally named sets in
// different folders are separate archives.
func TestExtractNestedRars_IndependentSets(t *testing.T) {
	env := newBatteryEnv(t)
	volume := func(path string, data []byte) archive.Content {
		c := archive.Content{InternalPath: path, Filename: filepath.Base(path), Size: int64(len(data)), PackedSize: int64(len(data))}
		for _, s := range env.registerContent(path, data, archivePartSize, 1.0, nil) {
			c.Segments = append(c.Segments, &metapb.SegmentData{Id: s.ID, EndOffset: int64(s.Bytes) - 1, SegmentSize: int64(s.Bytes)})
		}
		return c
	}
	extracted, rest := env.proc.rarProcessor.ExtractNestedRars(context.Background(), []archive.Content{
		volume("CD1/movie.rar", storedRar4(zipEntry{name: "one.avi", data: []byte("first disc")})),
		volume("CD2/movie.rar", storedRar4(zipEntry{name: "two.avi", data: []byte("second disc")})),
		volume("broken.rar", bytes.Repeat([]byte("junk"), 500)),
		volume("readme.txt", []byte("hello")),
	})
	names := func(cs []archive.Content) (out []string) {
		for _, c := range cs {
			out = append(out, c.Filename)
		}
		return out
	}
	require.Equal(t, []string{"one.avi", "two.avi"}, names(extracted))
	require.ElementsMatch(t, []string{"readme.txt", "broken.rar"}, names(rest))
}

// Same layouts below an encrypted outer archive: members are byte ranges of
// AES-CBC streams, so the payload has to map to offsets inside those streams.
func TestExpandNestedArchives_EncryptedParent(t *testing.T) {
	// A zip of all zips, itself split over the volumes of another RAR set, makes
	// the inner volumes span several encrypted streams.
	split := func(t *testing.T) []zipEntry {
		data := buildZip(t, zippedRarVolumes(t)...)
		cut := len(data)/2 + 7
		return storedRar4Volumes("wrap", "all.zip", data[:cut], data[cut:])
	}
	for name, members := range map[string]func(*testing.T) []zipEntry{"zips": zippedRarVolumes, "split volumes": split} {
		t.Run(name, func(t *testing.T) {
			env := newBatteryEnv(t)
			key, iv := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{9}, 16)
			block, err := aes.NewCipher(key)
			require.NoError(t, err)

			var contents []archive.Content
			plain := map[string][]byte{} // first segment ID → decrypted member
			for _, m := range members(t) {
				enc := append(bytes.Clone(m.data), make([]byte, (16-len(m.data)%16)%16)...)
				cipher.NewCBCEncrypter(block, iv).CryptBlocks(enc, enc)
				var segs []*metapb.SegmentData
				for _, s := range env.registerContent(m.name, enc, archivePartSize, 1.0, nil) {
					segs = append(segs, &metapb.SegmentData{Id: s.ID, EndOffset: int64(s.Bytes) - 1, SegmentSize: int64(s.Bytes)})
				}
				plain[segs[0].Id] = m.data
				contents = append(contents, archive.Content{
					InternalPath: m.name, Filename: m.name, Size: int64(len(m.data)), PackedSize: int64(len(enc)),
					Segments: segs, AesKey: key, AesIV: iv,
				})
			}

			got, err := archive.ExpandNestedArchives(context.Background(), contents, env.proc.poolManager, 1, 0, env.cfg.GetImportUnpackLimits(), env.proc.rarProcessor.ExtractNestedRars)
			require.NoError(t, err)
			got = slices.DeleteFunc(got, func(c archive.Content) bool { return c.Filename == "file_id.diz" })
			require.Len(t, got, 1)
			require.EqualValues(t, loadManifest(t, "rar_multi")[0].Size, got[0].Size)

			var payload []byte
			for _, ns := range got[0].NestedSources {
				member := plain[ns.Segments[0].Id]
				require.EqualValues(t, len(member), ns.InnerVolumeSize)
				payload = append(payload, member[ns.InnerOffset:ns.InnerOffset+ns.InnerLength]...)
			}
			require.True(t, bytes.Equal(loadFixture(t, loadManifest(t, "rar_multi")[0].Name), payload), "mapped ranges must yield the payload")
		})
	}
}
