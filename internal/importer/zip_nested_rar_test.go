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
	"testing"

	"github.com/kipsilabs/altmount/internal/importer/archive"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
	"github.com/stretchr/testify/require"
)

// storedRar4 builds a single-volume RAR4 archive with uncompressed members.
func storedRar4(entries ...zipEntry) []byte {
	var out bytes.Buffer
	out.WriteString("Rar!\x1a\x07\x00")
	block := func(kind byte, flags uint16, body []byte) {
		h := []byte{kind}
		h = binary.LittleEndian.AppendUint16(h, flags)
		h = binary.LittleEndian.AppendUint16(h, uint16(7+len(body)))
		h = append(h, body...)
		_ = binary.Write(&out, binary.LittleEndian, uint16(crc32.ChecksumIEEE(h)))
		out.Write(h)
	}
	block(0x73, 0, make([]byte, 6))
	for _, e := range entries {
		var b []byte
		b = binary.LittleEndian.AppendUint32(b, uint32(len(e.data)))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(e.data)))
		b = append(b, 3)
		b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(e.data))
		b = binary.LittleEndian.AppendUint32(b, 0)
		b = append(b, 20, 0x30)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(e.name)))
		b = binary.LittleEndian.AppendUint32(b, 0)
		b = append(b, e.name...)
		block(0x74, 0x8000, b)
		out.Write(e.data)
	}
	block(0x7b, 0x4000, nil)
	return out.Bytes()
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

// Same layout below an encrypted outer archive: volumes are byte ranges of an
// AES-CBC stream, so the payload has to map to offsets inside each decrypted zip.
func TestExpandZipContents_NestedRarInsideEncryptedParent(t *testing.T) {
	env := newBatteryEnv(t)
	key, iv := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{9}, 16)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)

	var contents []archive.Content
	plain := map[string][]byte{} // first segment ID → decrypted zip
	for _, z := range zippedRarVolumes(t) {
		enc := append(bytes.Clone(z.data), make([]byte, (16-len(z.data)%16)%16)...)
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(enc, enc)
		var segs []*metapb.SegmentData
		for _, s := range env.registerContent(z.name, enc, archivePartSize, 1.0, nil) {
			segs = append(segs, &metapb.SegmentData{Id: s.ID, EndOffset: int64(s.Bytes) - 1, SegmentSize: int64(s.Bytes)})
		}
		plain[segs[0].Id] = z.data
		contents = append(contents, archive.Content{
			InternalPath: z.name, Filename: z.name, Size: int64(len(z.data)), PackedSize: int64(len(enc)),
			Segments: segs, AesKey: key, AesIV: iv,
		})
	}

	got := archive.ExpandZipContents(context.Background(), contents, env.proc.poolManager, 1, 0, env.proc.rarProcessor.ExtractNestedRars)
	require.Len(t, got, 1)
	require.EqualValues(t, loadManifest(t, "rar_multi")[0].Size, got[0].Size)

	var payload []byte
	for _, ns := range got[0].NestedSources {
		zipData := plain[ns.Segments[0].Id]
		require.EqualValues(t, len(zipData), ns.InnerVolumeSize)
		payload = append(payload, zipData[ns.InnerOffset:ns.InnerOffset+ns.InnerLength]...)
	}
	require.True(t, bytes.Equal(loadFixture(t, loadManifest(t, "rar_multi")[0].Name), payload), "mapped ranges must yield the payload")
}
