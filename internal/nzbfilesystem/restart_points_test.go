package nzbfilesystem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/javi11/rardecode/v2"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/testsupport/fakepool"
)

const testArticle = 20_000

// rar5Handles returns a function that opens the file in a RAR5 fixture, which has a
// restart point at nearly every block, and the unpacked file.
func rar5Handles(t *testing.T, client *fakepool.Client) (open func() *unpackedFile, want []byte) {
	t.Helper()
	unpacked.files.Purge()
	t.Cleanup(unpacked.files.Purge)
	const archive = "../compressed/rar5/testdata/filters.rar"
	files, err := rardecode.List(archive)
	require.NoError(t, err)
	r, err := files[0].Open()
	require.NoError(t, err)
	want, err = io.ReadAll(r)
	require.NoError(t, err)
	infos, err := rardecode.ListArchiveInfo(archive)
	require.NoError(t, err)
	volume, err := os.ReadFile(archive)
	require.NoError(t, err)
	part := infos[0].Parts[0]
	packed := volume[part.DataOffset : part.DataOffset+part.PackedSize]
	h, err := compressed.RarHeader(volume[:part.DataOffset], part.PackedSize, int64(len(want)))
	require.NoError(t, err)

	var segments []*metapb.SegmentData
	for i := 0; i*testArticle < len(packed); i++ {
		data := packed[i*testArticle : min(len(packed), (i+1)*testArticle)]
		id := fmt.Sprintf("%s-%d", t.Name(), i)
		client.SetBehavior(id, fakepool.SegmentBehavior{Bytes: data})
		segments = append(segments, &metapb.SegmentData{Id: id, EndOffset: int64(len(data)) - 1, SegmentSize: int64(len(data))})
	}
	dir := t.TempDir()
	return func() *unpackedFile {
		f := openPacked(t, client, &fileHandleMeta{FileSize: int64(len(want)), SegmentData: segments},
			&metapb.Compression{PackedSize: part.PackedSize, RarHeader: h}, compressed.Decode)
		f.pointsDir, f.pointsDistance = dir, 1
		return f
	}, want
}

func readSome(f *unpackedFile, want []byte, off int64) error {
	b := make([]byte, 5000)
	n, err := f.ReadAt(b, off)
	if err != nil && err != io.EOF {
		return err
	}
	if !bytes.Equal(b[:n], want[off:min(off+5000, int64(len(want)))]) {
		return fmt.Errorf("wrong data at %d", off)
	}
	return nil
}

func TestReadFromRestartPoints(t *testing.T) {
	client := fakepool.New()
	open, want := rar5Handles(t, client)
	first := open()
	require.True(t, first.UnpacksOnRead())
	got, err := io.ReadAll(first)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got))
	require.NotNil(t, first.data)

	// As long as the unpacked file is there, it is used.
	require.True(t, open().UnpacksOnRead())
	unpacked.files.Purge()

	client.ResetCounters()
	f := open()
	require.False(t, f.UnpacksOnRead())
	require.NoError(t, readSome(f, want, int64(len(want))-2000))
	require.Nil(t, f.data)
	require.Less(t, client.TotalCalls(), int64(6), "must not download the whole file")
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	got, err = io.ReadAll(f)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got))

	// More open files than decoders, read at the same time.
	errs := make(chan error)
	for i := range 3 * maxDecoders {
		f := open()
		go func() {
			rnd := rand.New(rand.NewPCG(uint64(i), 1))
			var err error
			for range 15 {
				err = errors.Join(err, readSome(f, want, rnd.Int64N(int64(len(want)))))
			}
			errs <- err
		}()
	}
	for range 3 * maxDecoders {
		require.NoError(t, <-errs)
	}
	require.LessOrEqual(t, len(decoders.running), maxDecoders)
	require.NotEmpty(t, decoders.running)

	// An idle decoder is stopped and starts again.
	p := f.points
	require.NoError(t, readSome(f, want, 1000))
	p.stopIdle()
	require.False(t, p.r.Running())
	require.NoError(t, readSome(f, want, 6000))
	require.NoError(t, f.Close())
	require.NotContains(t, decoders.running, p)
	_, err = f.ReadAt(make([]byte, 1), 0)
	require.ErrorIs(t, err, ErrFileClosed)
}

func TestDamagedRestartPoints(t *testing.T) {
	client := fakepool.New()
	open, want := rar5Handles(t, client)
	require.NoError(t, readSome(open(), want, 0))
	f := open()
	path := pointsFile(f.pointsDir, f.key)
	good, err := os.ReadFile(path)
	require.NoError(t, err)
	for name, damage := range map[string]func([]byte) []byte{
		"cut off":     func(b []byte) []byte { return b[:len(b)/2] },
		"empty":       func([]byte) []byte { return nil },
		"wrong state": func(b []byte) []byte { b[len(b)/3] ^= 0xff; return b },
	} {
		t.Run(name, func(t *testing.T) {
			unpacked.files.Purge()
			require.NoError(t, os.WriteFile(path, damage(bytes.Clone(good)), 0o600))
			f := open()
			for off := int64(0); off < int64(len(want)); off += 30_000 {
				require.NoError(t, readSome(f, want, off))
			}
			require.NotNil(t, f.data, "unpacked as a whole")
			again, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, good, again, "saved again")
		})
	}
}

// A failed download says nothing about the restart points.
func TestRestartPointsSurviveDownloadErrors(t *testing.T) {
	client := fakepool.New()
	open, want := rar5Handles(t, client)
	require.NoError(t, readSome(open(), want, 0))
	unpacked.files.Purge()
	f := open()
	id := f.meta.SegmentData[len(f.meta.SegmentData)-1].Id
	works := client.BehaviorFor(id)
	client.SetBehavior(id, fakepool.SegmentBehavior{Err: errors.New("connection lost")})
	require.Error(t, readSome(f, want, int64(len(want))-100))
	require.FileExists(t, pointsFile(f.pointsDir, f.key))
	client.SetBehavior(id, works)
	require.NoError(t, readSome(f, want, int64(len(want))-100))
	require.Nil(t, f.data)

	// Closing ends a read that waits for data.
	f = open()
	client.SetBehavior(id, fakepool.SegmentBehavior{Latency: time.Minute, Bytes: works.Bytes})
	time.AfterFunc(50*time.Millisecond, func() { f.Close() })
	require.ErrorIs(t, readSome(f, want, int64(len(want))-100), ErrFileClosed)

	// So does the end of the reader's patience before the read could begin.
	f = open()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.openPoints().busy <- struct{}{}
	_, err := f.ReadAtContext(ctx, make([]byte, 1), 0)
	require.ErrorIs(t, err, context.Canceled)
	<-f.points.busy
	require.FileExists(t, filepath.Join(f.pointsDir, filepath.Base(pointsFile("", f.key))))
}
