package nzbfilesystem

import (
	"bytes"
	"compress/flate"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/testsupport/fakepool"
)

func packedHandle(t *testing.T, id string, plain []byte, damage bool) (open func() *unpackedFile) {
	t.Helper()
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.BestSpeed)
	require.NoError(t, err)
	_, err = w.Write(plain)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	packed := buf.Bytes()
	sum := crc32.ChecksumIEEE(plain)
	if damage {
		sum++
	}
	client := fakepool.New()
	client.SetBehavior(id, fakepool.SegmentBehavior{Bytes: packed})
	n := int64(len(packed))
	return func() *unpackedFile {
		return openPacked(t, client, &fileHandleMeta{
			FileSize:    int64(len(plain)),
			SegmentData: []*metapb.SegmentData{{Id: id, EndOffset: n - 1, SegmentSize: n}},
		}, &metapb.Compression{PackedSize: n, Crc32: sum}, compressed.Decode)
	}
}

func openPacked(t *testing.T, client *fakepool.Client, meta *fileHandleMeta, c *metapb.Compression, decode Unpacker) *unpackedFile {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f, err := newUnpackedFile(&MetadataVirtualFile{
		name:          "movie.mkv", // video: must still not be zero-filled
		ctx:           ctx,
		cancelCtx:     cancel,
		poolManager:   newFakePoolManager(client),
		streamTracker: noopStreamTracker{},
		maxPrefetch:   1,
		meta:          meta,
	}, c, decode, t.TempDir(), 4<<30)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return f
}

func TestUnpackedFileConcurrentHandles(t *testing.T) {
	plain := bytes.Repeat([]byte("comic page "), 50_000)
	open := packedHandle(t, "concurrent@test", plain, false)
	require.False(t, open().holeEligible())

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			f := open()
			if i%4 == 0 { // closing one handle must not fail the others
				go f.Close()
				_, _ = f.Read(make([]byte, 10))
				return
			}
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(plain, got) {
				t.Errorf("handle %d: %d bytes, err %v", i, len(got), err)
			}
		})
	}
	wg.Wait()
}

// Closing a handle while it unpacks must neither crash nor fail the others,
// however many runs in a row are lost that way.
func TestUnpackedFileClosedWhileUnpacking(t *testing.T) {
	c := &metapb.Compression{PackedSize: 3}
	client := fakepool.New()
	for round := range 50 {
		started := make(chan *unpackedFile, 4)
		doomed := make(map[context.Context]*unpackedFile)
		decode := func(_ *metapb.Compression, _ int64, packed io.Reader, w io.Writer) error {
			ctx := packed.(*packedReader).ctx
			if f := doomed[ctx]; f != nil {
				started <- f
				<-ctx.Done()
				return ctx.Err()
			}
			_, err := io.WriteString(w, "abc")
			return err
		}
		open := func() *unpackedFile {
			return openPacked(t, client, &fileHandleMeta{
				FileSize: 3, SegmentData: []*metapb.SegmentData{{Id: fmt.Sprint(round), EndOffset: 2, SegmentSize: 3}},
			}, c, decode)
		}
		healthy := open()
		for range 4 {
			f := open()
			doomed[f.ctx] = f
		}
		for _, f := range doomed {
			go f.Read(make([]byte, 1)) //nolint:errcheck // closed below
		}
		(<-started).Close()
		got := make(chan error, 1)
		go func() {
			_, err := io.ReadAll(healthy)
			got <- err
		}()
		for done := false; !done; {
			select {
			case f := <-started:
				f.Close()
			case err := <-got:
				require.NoError(t, err)
				done = true
			}
		}
	}

	closed := packedHandle(t, "closed@test", []byte("abc"), false)()
	closed.Close()
	_, err := closed.MetadataVirtualFile.Seek(0, io.SeekStart)
	require.ErrorIs(t, err, ErrFileClosed)
}

func TestUnpackedFileReportsDamage(t *testing.T) {
	open := packedHandle(t, "damaged@test", bytes.Repeat([]byte("x"), 1000), true)
	f := open()
	n, err := f.Read(make([]byte, 10))
	require.Error(t, err)
	require.NotErrorIs(t, err, io.EOF)
	require.Zero(t, n)

	// Known to be bad: not decoded again.
	f = open()
	f.decode = nil
	_, again := f.Read(make([]byte, 10))
	require.Equal(t, err, again)
}

// Files that share their first article must not share cached data.
func TestUnpackKeyCoversAllSegments(t *testing.T) {
	key := func(segs ...*metapb.SegmentData) unpackKey {
		return openPacked(t, fakepool.New(), &fileHandleMeta{FileSize: 9, SegmentData: segs}, &metapb.Compression{PackedSize: 4}, nil).key
	}
	a, b := &metapb.SegmentData{Id: "a", EndOffset: 1}, &metapb.SegmentData{Id: "b", EndOffset: 1}
	require.Equal(t, key(a, b), key(a, b))
	require.NotEqual(t, key(a, b), key(a, &metapb.SegmentData{Id: "c", EndOffset: 1}))
	require.NotEqual(t, key(a, b), key(&metapb.SegmentData{Id: "a", StartOffset: 1, EndOffset: 2}, b))
}

func TestPackedReaderStopsSlowDecoder(t *testing.T) {
	r := &packedReader{ctx: context.Background(), r: bytes.NewReader(make([]byte, 1000)), buf: make([]byte, 512), lastRead: time.Now(), left: time.Minute}
	n, err := r.Read(make([]byte, 500))
	require.NoError(t, err)
	require.Equal(t, decodeChunk, n)
	r.lastRead = time.Now().Add(-2 * time.Minute)
	_, err = r.Read(make([]byte, 500))
	require.Error(t, err)
	require.NoError(t, r.err) // the decoder's fault, not the download's
}

// Files dropped from the cache stay readable for those who have them open, and then
// free their space.
func TestUnpackCacheIsBounded(t *testing.T) {
	unpacked.files.Purge()
	defer unpacked.files.Purge()
	plain := bytes.Repeat([]byte("page "), 1000)
	f := packedHandle(t, "evicted@test", plain, false)()
	_, err := f.Read(make([]byte, 1))
	require.NoError(t, err)
	data := f.data

	dir := t.TempDir()
	for i := range byte(5) {
		makeRoom(1<<30, 4<<30)
		file, err := os.CreateTemp(dir, "")
		require.NoError(t, err)
		unpacked.files.Add(unpackKey{i}, unpackResult{data: &unpackedData{File: file, size: 1 << 30, refs: 1}})
	}
	require.Equal(t, 4, unpacked.files.Len())
	require.True(t, unpacked.files.Contains(unpackKey{4}))
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, left, 4)
	makeRoom(1<<30, 2<<30) // the limit was lowered
	require.Equal(t, 1, unpacked.files.Len())
	makeRoom(3<<30, 2<<30) // larger than the cache
	require.Zero(t, unpacked.files.Len())

	rest, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, plain[1:], rest)
	require.NoError(t, f.Close())
	_, err = data.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}
