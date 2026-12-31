package importer

import (
	"archive/zip"
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/javi11/nntppool/v5"
	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/testsupport/fakepool"
	"github.com/kipsilabs/altmount/internal/testsupport/nzbbuild"
)

// rar4Volumes stores members in volumes holding at most volSize data bytes each.
// One with a zip method is only marked as compressed.
func rar4Volumes(nameOf func(int) string, volSize int, members ...zipEntry) []zipEntry {
	type part struct {
		zipEntry
		total int
		flags uint16
	}
	vols := [][]part{nil}
	room := volSize
	for _, m := range members {
		for off := 0; off < len(m.data); {
			if room == 0 {
				vols, room = append(vols, nil), volSize
			}
			n := min(room, len(m.data)-off)
			p := part{zipEntry{name: m.name, data: m.data[off : off+n], method: m.method}, len(m.data), 0}
			if off > 0 {
				p.flags |= 0x01
			}
			if off+n < len(m.data) {
				p.flags |= 0x02
			}
			vols[len(vols)-1] = append(vols[len(vols)-1], p)
			off, room = off+n, room-n
		}
	}
	var out []zipEntry
	for i, parts := range vols {
		mainFlags, endFlags := uint16(0x0001), uint16(0x4000)
		if i == 0 {
			mainFlags |= 0x0100
		}
		if i < len(vols)-1 {
			endFlags |= 0x0001
		}
		v := bytes.NewBufferString(rar4Magic)
		if strings.Contains(nameOf(1), ".part") {
			mainFlags |= 0x0010
		}
		rar4Block(v, 0x73, mainFlags, make([]byte, 6))
		for _, p := range parts {
			method := byte(0x30)
			if p.method != zip.Store {
				method = 0x33
			}
			rar4Member(v, p.name, p.data, p.total, p.flags, method)
		}
		rar4Block(v, 0x7b, endFlags, nil)
		out = append(out, zipEntry{name: nameOf(i), data: v.Bytes()})
	}
	return out
}

func TestImportBattery_PartialRarSet(t *testing.T) {
	rollName := func(i int) string {
		if i == 0 {
			return "x.rar"
		}
		return fmt.Sprintf("x.r%02d", i-1)
	}
	partName := func(i int) string { return fmt.Sprintf("x.part%02d.rar", i+1) }
	content := func(b byte, n int) []byte { return bytes.Repeat([]byte{b, b + 1, b + 2}, n) }
	// With 9000 bytes per volume: a = 0-1, b = 1-3, c = 3-4, d = 4-6.
	books := func(b string) []zipEntry {
		return []zipEntry{
			{name: "a.pdf", data: content('a', 5000)}, {name: b, data: content('b', 5000)},
			{name: "c.pdf", data: content('c', 5000)}, {name: "d.pdf", data: content('d', 5000)},
		}
	}
	without := func(vols []zipEntry, gone ...int) []zipEntry {
		var out []zipEntry
		for i, v := range vols {
			if !slices.Contains(gone, i) {
				out = append(out, v)
			}
		}
		return out
	}

	for _, tc := range []struct {
		name string
		gone []int
		b    string
		off  bool
		want []string // nil: the import must fail
		why  string   // part of the reason why it is not imported partially
	}{
		{name: "first volume", gone: []int{0}, b: "b.pdf", want: []string{"b.pdf", "c.pdf", "d.pdf"}},
		{name: "middle volumes", gone: []int{2, 3}, b: "b.pdf", want: []string{"a.pdf", "d.pdf"}},
		{name: "last volume", gone: []int{6}, b: "b.pdf", want: []string{"a.pdf", "b.pdf", "c.pdf"}},
		{name: "nothing missing", b: "b.mkv", want: []string{"a.pdf", "b.mkv", "c.pdf", "d.pdf"}},
		{name: "setting off", gone: []int{2, 3}, b: "b.pdf", off: true},
		{name: "video misses its middle", gone: []int{2}, b: "b.mkv", why: `"b.mkv" is damaged`},
		{name: "video misses its start", gone: []int{0, 1}, b: "b.mkv", why: `"b.mkv" is damaged`},
		{name: "video is intact", gone: []int{5}, b: "b.mkv", why: `the release holds "b.mkv"`},
		{name: "nothing intact", gone: []int{1, 3, 5}, b: "b.pdf", why: "no file is intact"},
		{name: "archive lost", gone: []int{2}, b: "b.7z", why: `"b.7z" is damaged`},
		{name: "unknown file lost", gone: []int{2}, b: "4f1c9a", why: `"4f1c9a" is damaged`},
	} {
		for scheme, nameOf := range map[string]func(int) string{"roll": rollName, "part": partName} {
			vols := rar4Volumes(nameOf, 9000, books(tc.b)...)
			require.Len(t, vols, 7)
			for layout, build := range map[string]func() []zipEntry{
				"not posted":    func() []zipEntry { return without(vols, tc.gone...) },
				"articles gone": func() []zipEntry { return vols },
				"in rar": func() []zipEntry {
					return []zipEntry{{name: "outer.rar", data: storedRar4(without(vols, tc.gone...)...)}}
				},
				"in incomplete rar": func() []zipEntry {
					return without(rar4Volumes(func(i int) string { return "outer-" + nameOf(i) }, 9500, vols...), 2)
				},
			} {
				if layout == "in incomplete rar" && !slices.Equal(tc.gone, []int{2, 3}) {
					continue // the lost outer volume holds exactly these two
				}
				if layout == "in rar" && tc.name == "video is intact" {
					continue // a normal import takes the whole files before a nested gap
				}
				t.Run(tc.name+"/"+scheme+"/"+layout, func(t *testing.T) {
					env := newBatteryEnv(t)
					env.cfg.Import.AllowPartialArchives = new(bool)
					*env.cfg.Import.AllowPartialArchives = !tc.off
					env.cfg.Import.RenameToNzbName = new(bool)
					var posted []nzbbuild.File
					bytesOf := map[string][]byte{}
					for i, f := range build() {
						segs := env.registerContent(f.name, f.data, 1000, 1.0, nil)
						for j, s := range segs {
							bytesOf[s.ID] = f.data[j*1000 : min((j+1)*1000, len(f.data))]
							if layout == "articles gone" && slices.Contains(tc.gone, i) {
								env.client.SetBehavior(s.ID, fakepool.SegmentBehavior{Err: nntppool.ErrArticleNotFound})
							}
						}
						posted = append(posted, nzbbuild.File{Subject: f.name, Segments: segs})
					}
					_, _, err := env.runImport(nzbbuild.Build(posted...), "release")
					if tc.want == nil {
						require.Error(t, err)
						if tc.off {
							require.NotContains(t, err.Error(), "partial import")
						} else {
							require.ErrorContains(t, err, "partial import not possible")
							require.ErrorContains(t, err, tc.why)
						}
						return
					}
					require.NoError(t, err)
					require.ElementsMatch(t, tc.want, env.listDir("/release"))
					for _, m := range books(tc.b) {
						if !slices.Contains(tc.want, m.name) {
							continue
						}
						var got []byte
						for _, s := range env.readMeta("/release/" + m.name).SegmentData {
							got = append(got, bytesOf[s.Id][s.StartOffset:s.EndOffset+1]...)
						}
						require.True(t, bytes.Equal(m.data, got), m.name)
					}
				})
			}
		}
	}
}

// Releases other than one damaged set of books. Each is imported with the setting
// off and on: unless partial names what is imported partially, both must agree.
func TestImportBattery_PartialImportScope(t *testing.T) {
	pdf := func(name string, b byte) zipEntry {
		return zipEntry{name: name, data: bytes.Repeat([]byte{b, b + 1}, 7500)}
	}
	mkv := zipEntry{name: "ep.mkv", data: append([]byte("\x1a\x45\xdf\xa3"), bytes.Repeat([]byte("video"), 6000)...)}
	roll := func(base string) func(int) string {
		return func(i int) string {
			if i == 0 {
				return base + ".rar"
			}
			return fmt.Sprintf("%s.r%02d", base, i-1)
		}
	}
	from := func(n int, format string) func(int) string {
		return func(i int) string { return fmt.Sprintf(format, i+n) }
	}
	// 9000 bytes per volume: a = 0-1, b = 1-3, c = 3-4.
	books := []zipEntry{pdf("a.pdf", 'a'), pdf("b.pdf", 'b'), pdf("c.pdf", 'c')}
	set := func(nameOf func(int) string) []zipEntry { return rar4Volumes(nameOf, 9000, books...) }
	drop := func(vols []zipEntry, i int) []zipEntry { return slices.Delete(slices.Clone(vols), i, i+1) }
	join := func(lists ...[]zipEntry) []zipEntry { return slices.Concat(lists...) }
	zipped := func(entries []zipEntry) (out []zipEntry) {
		for _, e := range entries {
			out = append(out, zipEntry{name: strings.ReplaceAll(e.name, ".", "_") + ".zip", data: buildZip(t, e)})
		}
		return out
	}
	single := func(name string, members ...zipEntry) zipEntry {
		return zipEntry{name: name, data: storedRar4(members...)}
	}

	for _, tc := range []struct {
		name    string
		files   []zipEntry
		dead    map[string]int // articles that are gone, by file
		sample  int
		partial []string
	}{
		{name: "healthy", files: set(roll("x"))},
		{name: "healthy from part00", files: set(from(0, "x.part%02d.rar"))},
		{name: "healthy from 000", files: set(from(0, "x.%03d"))},
		{name: "healthy from 001", files: set(from(1, "x.%03d"))},
		{name: "healthy without extensions", files: set(from(1, "vol%02d"))},
		{name: "healthy zips", files: zipped(set(roll("x")))},
		{name: "volume missing", files: drop(set(roll("x")), 2), partial: []string{"a.pdf", "c.pdf"}},
		{name: "volume missing from part00", files: drop(set(from(0, "x.part%02d.rar")), 2), partial: []string{"a.pdf", "c.pdf"}},
		{name: "volume missing from 001", files: drop(set(from(1, "x.%03d")), 2), partial: []string{"a.pdf", "c.pdf"}},
		{name: "zip missing", files: zipped(drop(set(roll("x")), 2)), partial: []string{"a.pdf", "c.pdf"}},
		{name: "zip dead", files: zipped(set(roll("x"))), dead: map[string]int{"x_r01.zip": 0}, partial: []string{"a.pdf", "c.pdf"}},
		{name: "with loose cover", files: join(drop(set(roll("x")), 2), []zipEntry{{name: "cover.jpg", data: []byte("\xff\xd8\xffcover")}}), partial: []string{"a.pdf", "c.pdf", "release.jpg"}},
		{
			// The sparse check does not see the dead article in the middle of b.
			name: "dead article between samples", files: set(roll("x")), dead: map[string]int{"x.r01": 4}, sample: 1,
		},
		{name: "same, with another volume missing", files: drop(set(roll("x")), 4), dead: map[string]int{"x.r00": 8, "x.r01": 4}, sample: 1, partial: []string{"a.pdf"}},

		{name: "a second set with a video", files: join(drop(set(roll("x")), 2), drop(rar4Volumes(roll("ep"), 9000, mkv), 1))},
		{name: "a second set with a whole video", files: join(drop(set(roll("x")), 2), rar4Volumes(roll("ep"), 9000, mkv))},
		{name: "a loose video", files: join(drop(set(roll("x")), 2), []zipEntry{mkv})},
		{name: "a dead loose video", files: join(drop(set(roll("x")), 2), []zipEntry{mkv}), dead: map[string]int{"ep.mkv": 3}},
		{name: "a dead split video", files: join(drop(set(roll("x")), 2), []zipEntry{{name: "ep.mkv.001", data: mkv.data}}), dead: map[string]int{"ep.mkv.001": 0}},
		{name: "a dead archive of its own", files: join(drop(set(roll("x")), 2), []zipEntry{single("ep.rar", mkv)}), dead: map[string]int{"ep.rar": 0}},
		{
			// ep2 is lost with the outer volume, and what it held is not known.
			name: "a lost zip among whole ones",
			files: drop(rar4Volumes(roll("outer"), 9000,
				zipEntry{name: "ep1.zip", data: buildZip(t, books[0])}, zipEntry{name: "ep2.zip", data: buildZip(t, mkv)}, zipEntry{name: "ep3.zip", data: buildZip(t, books[1])}), 3),
		},
		{
			name: "a lost single rar among whole ones",
			files: drop(rar4Volumes(roll("outer"), 9000,
				single("ep1.rar", books[0]), single("ep2.rar", mkv), single("ep3.rar", books[1])), 3),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(on bool) ([]string, error) {
				env := newBatteryEnv(t)
				env.cfg.Import.AllowPartialArchives = &on
				env.cfg.Import.RenameToNzbName = new(bool)
				env.cfg.Import.AllowedFileExtensions = append(env.cfg.Import.AllowedFileExtensions, ".jpg")
				if tc.sample > 0 {
					env.cfg.Import.SegmentSamplePercentage = tc.sample
				}
				var posted []nzbbuild.File
				for _, f := range tc.files {
					segs := env.registerContent(f.name, f.data, 1000, 1.0, nil)
					if i, ok := tc.dead[f.name]; ok {
						env.client.SetBehavior(segs[i].ID, fakepool.SegmentBehavior{Err: nntppool.ErrArticleNotFound})
					}
					posted = append(posted, nzbbuild.File{Subject: f.name, Segments: segs})
				}
				_, _, err := env.runImport(nzbbuild.Build(posted...), "release")
				if err != nil {
					return nil, err
				}
				names := env.listDir("/release")
				for _, name := range names {
					require.Equal(t, on && tc.partial != nil && name != "release.jpg", env.readMeta("/release/"+name).PartialRelease, name)
				}
				return names, nil
			}
			off, offErr := run(false)
			got, err := run(true)
			t.Logf("off: %v %v\non: %v %v", off, offErr, got, err)
			if tc.partial != nil {
				require.NoError(t, err)
				require.ElementsMatch(t, tc.partial, got)
				return
			}
			require.Equal(t, offErr == nil, err == nil)
			require.ElementsMatch(t, off, got)
			if strings.HasPrefix(tc.name, "healthy") {
				require.NoError(t, err)
			}
		})
	}
}

// A dead article that only the check of the kept files finds.
func TestImportBattery_PartialImportChecksKeptFiles(t *testing.T) {
	env := newBatteryEnv(t)
	on := true
	env.cfg.Import.AllowPartialArchives = &on
	env.cfg.Import.RenameToNzbName = new(bool)
	var posted []nzbbuild.File
	pdf := func(name string) zipEntry { return zipEntry{name: name, data: bytes.Repeat([]byte(name), 3000)} }
	vols := rar4Volumes(func(i int) string { return fmt.Sprintf("x.part%02d.rar", i+1) }, 9000, pdf("a.pdf"), pdf("b.pdf"), pdf("c.pdf"))
	for i, f := range vols { // a = 0-1, b = 1-3, c = 3-4
		segs := env.registerContent(f.name, f.data, 1000, 1.0, nil)
		if i == 0 {
			env.client.SetBehavior(segs[4].ID, fakepool.SegmentBehavior{Err: nntppool.ErrArticleNotFound})
		}
		if i != 2 {
			posted = append(posted, nzbbuild.File{Subject: f.name, Segments: segs})
		}
	}
	_, _, err := env.runImport(nzbbuild.Build(posted...), "release")
	require.NoError(t, err)
	require.Equal(t, []string{"c.pdf"}, env.listDir("/release"))
}
