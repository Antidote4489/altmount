package importer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	"github.com/kipsilabs/altmount/internal/nzbfilesystem"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
)

// Restart points of an imported video are created in the background, follow the file
// when it is moved, and go away with it.
func TestRestartPointsAfterImport(t *testing.T) {
	env := newBatteryEnv(t)
	distance := 1
	env.cfg.Import.RestartPointDistanceMB = &distance
	segs := env.registerContent("video", loadFixture(t, "rar5_compressed_video.rar"), 10_000, 1.0, nil)
	_, _, err := env.runImport(nzbbuild.Build(nzbbuild.File{Subject: "video.rar", Segments: segs}), "video")
	require.NoError(t, err)

	mrf := nzbfilesystem.NewMetadataRemoteFile(env.svc, nil, nil, nil, processorTestPoolManager{client: env.client},
		func() *config.Config { return env.cfg }, discardTracker{}, nil)
	mrf.SetUnpacker(compressed.Decode, filepath.Join(env.configDir, "unpacked"))
	dir := filepath.Join(env.configDir, "restart-points")
	mrf.SetRestartPoints(dir)
	fs := nzbfilesystem.NewNzbFilesystem(mrf)
	points := func() []string {
		found, err := filepath.Glob(filepath.Join(dir, "*"))
		require.NoError(t, err)
		return found
	}
	// run starts the background job, which begins with a cleanup, until done.
	run := func(done func() bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { fs.RunRestartPoints(ctx); close(stopped) }()
		require.Eventually(t, done, 10*time.Second, 5*time.Millisecond)
		cancel()
		<-stopped
	}
	ctx := context.Background()

	off := false
	env.cfg.Import.CreateRestartPoints = &off
	fs.QueueRestartPoints(ctx, []string{"/video"})
	env.cfg.Import.CreateRestartPoints = nil
	env.client.ResetCounters()
	fs.QueueRestartPoints(ctx, []string{"/video", "/gone"})
	run(func() bool { return len(points()) == 2 })
	require.Zero(t, env.client.BodyPriorityCalls()+env.client.BodyStreamPriorityCalls(), "must yield to playback")
	require.EqualValues(t, len(segs), env.client.TotalCalls(), "downloaded once")
	require.NoDirExists(t, filepath.Join(env.configDir, "unpacked"), "the video must not be written to disk")

	env.client.ResetCounters()
	f, err := fs.Open(ctx, "/video/video.mkv")
	require.NoError(t, err)
	info, err := f.Stat()
	require.NoError(t, err)
	b := make([]byte, 100)
	_, err = f.ReadAt(b, info.Size()-100)
	require.NoError(t, err)
	require.Less(t, env.client.TotalCalls(), int64(len(segs)/2))
	require.NoError(t, f.Close())

	age := func() {
		old := time.Now().Add(-48 * time.Hour)
		for _, p := range points() {
			require.NoError(t, os.Chtimes(p, old, old))
		}
	}
	hint := func() string {
		found, err := filepath.Glob(filepath.Join(dir, "*.path"))
		require.NoError(t, err)
		if len(found) == 0 {
			return ""
		}
		path, err := os.ReadFile(found[0])
		require.NoError(t, err)
		return string(path)
	}
	require.Equal(t, "/video/video.mkv", hint())
	require.NoError(t, env.svc.RenameFileMetadata("/video/video.mkv", "/moved/film.mkv"))
	age()
	run(func() bool { return hint() == "/moved/film.mkv" })
	require.Len(t, points(), 2)

	age()
	leftover := filepath.Join(dir, "new-123")
	require.NoError(t, os.WriteFile(leftover, nil, 0o600))
	age()
	run(func() bool { _, err := os.Stat(leftover); return err != nil })
	require.Len(t, points(), 2, "still used")

	require.NoError(t, env.svc.DeleteFileMetadata(ctx, "/moved/film.mkv"))
	age()
	run(func() bool { return len(points()) == 0 })
}
