package rar5_test

import (
	"bytes"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/javi11/rardecode/v2"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/compressed/rar5"
)

// open returns the first file of an archive: what it is, packed and unpacked by
// rardecode. The fixture needs the delta and the x86 filter.
func open(t testing.TB, archive string) (f rar5.File, packed, want []byte) {
	t.Helper()
	infos, err := rardecode.ListArchiveInfo(archive)
	require.NoError(t, err)
	var before []byte
	for _, p := range infos[0].Parts {
		volume, err := os.ReadFile(p.Path)
		require.NoError(t, err)
		packed = append(packed, volume[p.DataOffset:p.DataOffset+p.PackedSize]...)
		before = volume[:p.DataOffset]
	}
	h, err := compressed.RarHeader(before[max(0, len(before)-compressed.RarHeaderWindow):], int64(len(packed)), infos[0].TotalUnpackedSize)
	require.NoError(t, err)
	f, ok := rar5.ParseHeader(h, infos[0].TotalUnpackedSize)
	require.True(t, ok)
	files, err := rardecode.List(archive)
	require.NoError(t, err)
	r, err := files[0].Open()
	require.NoError(t, err)
	want, err = io.ReadAll(r)
	require.NoError(t, err)
	return f, packed, want
}

func record(t testing.TB, f rar5.File, packed, want []byte, distance int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x", "points")
	var got bytes.Buffer
	pointsErr, err := f.Unpack(bytes.NewReader(packed), &got, path, distance)
	require.NoError(t, err)
	require.NoError(t, pointsErr)
	require.True(t, bytes.Equal(want, got.Bytes()))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "temporary file left")
	return path
}

func reader(f rar5.File, packed, points []byte) (*rar5.Reader, error) {
	return rar5.NewReader(f, bytes.NewReader(packed), bytes.NewReader(points), int64(len(points)))
}

// RAR5_ARCHIVE runs the test with another (large) archive.
func TestReadFromPoints(t *testing.T) {
	archive, distance := "testdata/filters.rar", int64(1)
	if a := os.Getenv("RAR5_ARCHIVE"); a != "" {
		archive, distance = a, 16<<20
	}
	f, packed, want := open(t, archive)
	path := record(t, f, packed, want, distance)
	points, err := os.ReadFile(path)
	require.NoError(t, err)
	t.Logf("points take %d bytes, %.2f %%", len(points), 100*float64(len(points))/float64(len(want)))

	r, err := reader(f, packed, points)
	require.NoError(t, err)
	require.Greater(t, r.Points(), 1)
	all := make([]byte, len(want)+1)
	n, err := r.ReadAt(all, 0)
	require.Equal(t, io.EOF, err)
	require.True(t, bytes.Equal(want, all[:n]), "from start to end")

	rnd := rand.New(rand.NewPCG(1, 2))
	for i := range 200 {
		off := rnd.Int64N(f.Size)
		if i%3 == 1 { // near the last read, also backwards
			off = max(0, min(f.Size-1, off%200_000+int64(i)*f.Size/250))
		}
		if i%10 == 0 {
			r.Stop()
		}
		b := make([]byte, 1+rnd.IntN(100_000))
		n, err := r.ReadAt(b, off)
		if err != io.EOF {
			require.NoError(t, err)
			require.Len(t, b, n)
		}
		require.True(t, bytes.Equal(want[off:off+int64(n)], b[:n]), "read %d at %d", i, off)
	}
}

func TestPointsNotSaved(t *testing.T) {
	f, packed, _ := open(t, "testdata/filters.rar")
	path := filepath.Join(t.TempDir(), "points")
	bad := f
	bad.CRC++
	_, err := bad.Unpack(bytes.NewReader(packed), io.Discard, path, 1)
	require.ErrorIs(t, err, rar5.ErrCorrupt)
	_, err = f.Unpack(bytes.NewReader(packed[:len(packed)/2]), io.Discard, path, 1)
	require.Error(t, err)
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Whatever happens to the points file, reads fail or are right.
func TestDamagedPoints(t *testing.T) {
	f, packed, want := open(t, "testdata/filters.rar")
	points, err := os.ReadFile(record(t, f, packed, want, 1))
	require.NoError(t, err)
	check := func(points []byte) {
		r, err := reader(f, packed, points)
		if err != nil {
			require.ErrorIs(t, err, rar5.ErrPoints)
			return
		}
		b := make([]byte, 10)
		if _, err := r.ReadAt(b, f.Size-10); err != nil {
			require.ErrorIs(t, err, rar5.ErrPoints)
			return
		}
		require.Equal(t, want[f.Size-10:], b)
	}
	for i := 0; i < len(points); i += 1 + i/40 {
		check(points[:i])
		damaged := bytes.Clone(points)
		damaged[i] ^= 0x10
		check(damaged)
	}
	other := f
	other.CRC++
	_, err = reader(other, packed, points)
	require.ErrorIs(t, err, rar5.ErrPoints)
}

func FuzzDecoder(f *testing.F) {
	file, packed, want := open(f, "testdata/filters.rar")
	points, err := os.ReadFile(record(f, file, packed, want, 1))
	require.NoError(f, err)
	f.Add(packed[:3000], uint32(3000), byte(0))
	f.Add(packed[len(packed)-3000:], uint32(len(packed)-3000), byte(9))
	f.Fuzz(func(t *testing.T, change []byte, at uint32, table byte) {
		p, damaged := bytes.Clone(packed), bytes.Clone(points)
		copy(p[int(at)%len(p):], change)
		damaged[len(damaged)-1-int(at)%len(damaged)] ^= table
		r, err := reader(file, p, damaged)
		if err != nil {
			return
		}
		b := make([]byte, 5000)
		for off := int64(0); off < file.Size; off += 90_000 {
			_, _ = r.ReadAt(b, off)
		}
	})
}
