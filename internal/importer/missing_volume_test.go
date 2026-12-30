package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/javi11/nntppool/v5"
	"github.com/javi11/nzbparser"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/par2repair"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
	"github.com/kipsilabs/altmount/internal/testsupport/par2gen"
	"github.com/kipsilabs/altmount/internal/usenet"
)

type mapFetcher map[string][]byte

func (m mapFetcher) Fetch(_ context.Context, id string) ([]byte, error) {
	if data, ok := m[id]; ok {
		return data, nil
	}
	return nil, nntppool.ErrArticleNotFound
}

// A RAR set posted as .jpg whose NZB leaves out one volume: the import waits for a
// PAR2 repair, which rebuilds the volume, and then succeeds and plays.
func TestImportBattery_VolumeMissingFromNzb(t *testing.T) {
	const volumes, absent = 14, 6
	for name, tc := range map[string]struct {
		par2Name string
		partSize int
		others   bool
	}{
		"PAR2 has the posted names": {"Rel.2024.part%03d.jpg", 4000, false},
		"PAR2 has the RAR names":    {"Rel.2024.part%03d.rar", 4000, false},
		// Matched by content, which takes the first 16 KiB or the whole file.
		"PAR2 has other names": {"original.part%03d.rar", 16000, false},
		// Volumes and PAR2 files of other releases are in the NZB too.
		"beside other sets":              {"Rel.2024.part%03d.jpg", 4000, true},
		"beside other sets, other names": {"original.part%03d.rar", 16000, true},
	} {
		t.Run(name, func(t *testing.T) {
			par2Name, partSize := tc.par2Name, tc.partSize
			entries := loadManifest(t, "rar_widthmismatch")
			env := newBatteryEnv(t)
			on := true
			env.cfg.Par2Repair.Enabled, env.cfg.Par2Repair.RepairOnImport = &on, &on
			repairs := &nzbRepairs{}
			env.proc.SetRepairEnqueuer(repairs)

			articles := mapFetcher{}
			post := func(file string, data []byte) nzbbuild.File {
				segs := env.registerContent(file, data, partSize, 1.03, &nntppool.YEncMeta{FileSize: int64(len(data))})
				for i, s := range segs {
					articles[s.ID] = data[i*partSize : min((i+1)*partSize, len(data))]
				}
				return nzbbuild.File{Subject: file, Segments: segs}
			}

			var files []nzbbuild.File
			var members []par2gen.FileEntry
			for i := 1; i <= volumes; i++ {
				fixture := fmt.Sprintf("archive.part%02d.rar", i)
				if i > 9 {
					fixture = fmt.Sprintf("archive.part%03d.rar", i)
				}
				data := loadFixture(t, filepath.Join("rar_widthmismatch", fixture))
				members = append(members, par2gen.FileEntry{Name: fmt.Sprintf(par2Name, i), Content: data})
				if i != absent {
					files = append(files, post(fmt.Sprintf("Rel.2024.part%03d.jpg", i), data))
				}
			}
			set := par2gen.BuildFull(1024, members, 24)
			files = append(files, post("Rel.2024.par2", set.Index))
			for i, v := range set.Volumes {
				files = append(files, post(fmt.Sprintf("Rel.2024.vol%02d+01.par2", i), v))
			}
			if tc.others {
				size := len(members[0].Content)
				junk := func(seed byte) []byte {
					data := make([]byte, size)
					for i := range data {
						data[i] = byte(i*7) ^ byte(i>>8) ^ seed
					}
					return data
				}
				// A set that cannot be unpacked, with PAR2 files that repair nothing here.
				var second []par2gen.FileEntry
				for i := 1; i <= 5; i++ {
					e := par2gen.FileEntry{Name: fmt.Sprintf("Second.part%03d.jpg", i), Content: junk(byte(i))}
					second = append(second, e)
					files = append(files, post(e.Name, e.Content))
				}
				// A single volume of a release whose other files are not here at all. Its PAR2
				// files are the largest, so they are read last.
				stray := par2gen.FileEntry{Name: "Stray.part235.jpg", Content: junk(99)}
				files = append(files, post(stray.Name, stray.Content))
				for name, set := range map[string]par2gen.FullSet{
					"Second": par2gen.BuildFull(512, second, 3),
					"Stray":  par2gen.BuildFull(32768, []par2gen.FileEntry{stray, {Name: "Stray.part234.jpg", Content: junk(98)}}, 2),
				} {
					files = append(files, post(name+".par2", set.Index))
					for i, v := range set.Volumes {
						// Each volume repeats the metadata, as real ones do.
						files = append(files, post(fmt.Sprintf("%s.vol%02d+01.par2", name, i), append(append([]byte{}, set.Index...), v...)))
					}
				}
			}
			path := nzbbuild.WriteTemp(t, nzbbuild.Build(files...), "archive")
			run := func() error {
				_, _, err := env.proc.ProcessNzbFile(t.Context(), path, filepath.Dir(path), 1, nil, nil, nil, nil, nil, nil)
				return err
			}

			if err := run(); !errors.Is(err, ErrDeferredForRepair) {
				t.Fatalf("err = %v, want the import to wait for a repair", err)
			}
			require.Len(t, repairs.failing, 1)

			raw, err := os.Open(path)
			require.NoError(t, err)
			defer raw.Close()
			n, err := nzbparser.Parse(raw)
			require.NoError(t, err)
			log := slog.New(slog.DiscardHandler)
			// The absent volume is 7.6 % of the archive.
			res, err := par2repair.ResolveFromNzb(t.Context(), n, repairs.failing, articles,
				par2repair.Caps{MaxRepairRatio: 0.1, MaxMemoryBytes: 64 << 20}, log, nil)
			require.NoError(t, err)
			patches := par2repair.NewPatchStore(t.TempDir())
			require.NoError(t, par2repair.RunJob(t.Context(), res.Plan, res.Index, res.Par2Files, articles, patches, log))

			env.proc.SetPatchIndex(patches)
			usenet.SetDefaultPatchLookup(func(id string) []byte { p, _ := patches.Get(id); return p })
			t.Cleanup(func() { usenet.SetDefaultPatchLookup(nil) })
			require.NoError(t, run(), "import after the repair")
			assertInnerFile(t, env, "/archive", entries)

			got, err := io.ReadAll(openImported(t, env, t.Context(), "/archive/"+env.listDir("/archive")[0]))
			require.NoError(t, err)
			want := loadFixture(t, entries[0].Name)
			require.Len(t, got, len(want))
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("content differs from byte %d on", i)
				}
			}
		})
	}
}

type nzbRepairs struct{ failing []string }

func (r *nzbRepairs) Enqueue(context.Context, string, string) {}
func (r *nzbRepairs) EnqueueNzb(_ context.Context, _ string, id string) {
	r.failing = append(r.failing, id)
}
