package compressed

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/javi11/rardecode/v2"
	"github.com/stretchr/testify/require"

	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

const fixtures = "../importer/testdata"

// member returns the packed bytes of a member and the header built for it.
func member(t *testing.T, archive, name string) (rardecode.ArchiveFileInfo, []byte, []byte, error) {
	t.Helper()
	infos, err := rardecode.ListArchiveInfo(filepath.Join(fixtures, archive))
	require.NoError(t, err)
	for _, af := range infos {
		if af.Name != name {
			continue
		}
		require.True(t, af.Compressed)
		var packed, before []byte
		for _, p := range af.Parts {
			vol, err := os.ReadFile(p.Path)
			require.NoError(t, err)
			packed = append(packed, vol[p.DataOffset:p.DataOffset+p.PackedSize]...)
			before = vol[:p.DataOffset]
		}
		h, err := RarHeader(before, af.TotalPackedSize, af.TotalUnpackedSize)
		return af, packed, h, err
	}
	t.Fatalf("%s not found in %s", name, archive)
	return rardecode.ArchiveFileInfo{}, nil, nil, nil
}

func TestRarMembers(t *testing.T) {
	for _, tc := range []struct{ archive, name string }{
		{"rar4_compressed.rar", "LibarchiveAddingTest.html"},
		{"rar4_compressed.rar", "testdir/test.txt"},                  // larger packed than unpacked
		{"rar4_compressed.rar", "testdir/LibarchiveAddingTest.html"}, // not the first member
		{"nested_nzb/compressed.rar", "release.nzb"},                 // RAR5
		{"nested_nzb/multi.part1.rar", "release.nzb"},                // split over three volumes
		{"nested_nzb/solid.rar", "sidecar.nfo"},                      // starts a solid block
	} {
		t.Run(tc.archive+"/"+tc.name, func(t *testing.T) {
			af, packed, h, err := member(t, tc.archive, tc.name)
			require.NoError(t, err)

			files, err := rardecode.List(filepath.Join(fixtures, tc.archive))
			require.NoError(t, err)
			var want []byte
			for _, f := range files {
				if f.Name == tc.name {
					r, err := f.Open()
					require.NoError(t, err)
					want, err = io.ReadAll(r)
					require.NoError(t, err)
				}
			}

			c := &metapb.Compression{PackedSize: af.TotalPackedSize, RarHeader: h}
			got, err := decode(c, af.TotalUnpackedSize, bytes.NewReader(packed))
			require.NoError(t, err)
			require.True(t, bytes.Equal(want, got))

			packed[len(packed)/2] ^= 0xff
			_, err = decode(c, af.TotalUnpackedSize, bytes.NewReader(packed))
			require.Error(t, err, "damaged data must not be served")
		})
	}
}

func TestRarHeaderRejects(t *testing.T) {
	_, _, _, err := member(t, "nested_nzb/solid.rar", "release.nzb")
	require.ErrorIs(t, err, ErrUnsupported)
	_, err = RarHeader(bytes.Repeat([]byte{0x74, 0x20, 0}, 500), 10, 10)
	require.Error(t, err)
}

// Files above 4 GB have the upper half of their sizes in a separate field of RAR4.
func TestRar4HeaderOfLargeFile(t *testing.T) {
	const packed, size = 5<<30 + 7, 6<<30 + 9
	header := func(flags uint16) []byte {
		h := make([]byte, 32, 45)
		h[2] = 0x74
		binary.LittleEndian.PutUint16(h[3:], flags|0x8000|0x2) // has data, continues
		binary.LittleEndian.PutUint32(h[7:], 1000)             // packed size of this part
		binary.LittleEndian.PutUint32(h[11:], size&0xffffffff)
		h[24], h[25] = 29, 0x33
		h[26] = 5 // name length
		if flags&0x100 != 0 {
			h = append(h, 0, 0, 0, 0, size>>32, 0, 0, 0)
		}
		h = append(h, "a.mkv"...)
		binary.LittleEndian.PutUint16(h[5:], uint16(len(h)))
		return rar4Block(h, 0)
	}
	h, _, _ := rar4FileHeader(header(0x100), packed)
	require.NotNil(t, h)
	fh, err := parseHeader(h)
	require.NoError(t, err)
	require.EqualValues(t, packed, fh.PackedSize)
	require.EqualValues(t, size, fh.UnPackedSize)

	h, _, _ = rar4FileHeader(header(0), packed)
	require.Nil(t, h, "no room for the packed size")
}

func TestDecodeLimits(t *testing.T) {
	stored := []byte{1, 3, 0, 0xfc, 0xff, 'a', 'b', 'c'} // deflate "stored" block
	c := &metapb.Compression{Crc32: crc32.ChecksumIEEE([]byte("abc"))}
	got, err := decode(c, 3, bytes.NewReader(stored))
	require.NoError(t, err)
	require.Equal(t, "abc", string(got))
	for _, size := range []int64{0, 2, 4, MaxFileSize + 1} {
		_, err := decode(c, size, bytes.NewReader(stored))
		require.Error(t, err, size)
	}
	_, err = decode(&metapb.Compression{Crc32: 1}, 3, bytes.NewReader(stored))
	require.Error(t, err)
}

func decode(c *metapb.Compression, size int64, packed io.Reader) ([]byte, error) {
	var out bytes.Buffer
	err := Decode(c, size, packed, &out)
	return out.Bytes(), err
}
