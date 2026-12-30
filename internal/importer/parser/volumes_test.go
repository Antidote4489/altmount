package parser

import (
	"fmt"
	"testing"

	"github.com/javi11/nzbparser"

	"github.com/kipsilabs/altmount/internal/holes"
)

func volumeFile(name string, segments, size int) nzbparser.NzbFile {
	f := nzbparser.NzbFile{Filename: name, Subject: fmt.Sprintf("%q yEnc (1/%d)", name, segments)}
	for i := 1; i <= segments; i++ {
		f.Segments = append(f.Segments, nzbparser.NzbSegment{Number: i, Bytes: size, ID: fmt.Sprintf("%s-%d@t", name, i)})
	}
	return f
}

// volumeSet posts name(1..last) without the numbers in absent, plus a PAR2 file.
func volumeSet(name func(int) string, last int, absent ...int) *nzbparser.Nzb {
	n := &nzbparser.Nzb{}
	skip := map[int]bool{}
	for _, a := range absent {
		skip[a] = true
	}
	for i := 1; i <= last; i++ {
		if skip[i] {
			continue
		}
		segments := 5
		if i == last {
			segments = 2
		}
		n.Files = append(n.Files, volumeFile(name(i), segments, 1000))
	}
	n.Files = append(n.Files, volumeFile("rel.vol0+1.par2", 2, 1000))
	return n
}

func TestPrepareNzbInsertsMissingVolume(t *testing.T) {
	for _, tc := range []struct {
		name          string
		volume        func(int) string
		want, subject string
	}{
		{"part", func(i int) string { return fmt.Sprintf("Rel.part%03d.rar", i) }, "Rel.part003.rar", `"Rel.part003.rar" yEnc (1/5)`},
		{"part as jpg", func(i int) string { return fmt.Sprintf("Rel.part%03d.jpg", i) }, "Rel.part003.rar", `"Rel.part003.jpg" yEnc (1/5)`},
		{"numeric", func(i int) string { return fmt.Sprintf("Rel.7z.%03d", i) }, "Rel.7z.003", `"Rel.7z.003" yEnc (1/5)`},
		{"old style", func(i int) string {
			if i == 1 {
				return "Rel.rar"
			}
			return fmt.Sprintf("Rel.r%02d", i-2)
		}, "Rel.r01", `"Rel.r01" yEnc (1/5)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := volumeSet(tc.volume, 9, 3)
			before := len(n.Files)
			if got := PrepareNzb(n, true); got != 5 {
				t.Fatalf("inserted %d placeholders, want 5", got)
			}
			if len(n.Files) != before+1 {
				t.Fatalf("%d files, want one more than %d", len(n.Files), before)
			}
			f := n.Files[before]
			if f.Filename != tc.want || f.Subject != tc.subject {
				t.Errorf("inserted %q with subject %q, want %q with %q", f.Filename, f.Subject, tc.want, tc.subject)
			}
			for _, s := range f.Segments {
				if !holes.IsPlaceholderID(s.ID) || s.Bytes != 1000 {
					t.Errorf("segment %+v is no placeholder of the usual size", s)
				}
			}

			// The importer and the repair prepare the NZB on their own, and
			// patches are found by ID.
			again := volumeSet(tc.volume, 9, 3)
			PrepareNzb(again, true)
			for i, s := range again.Files[before].Segments {
				if s.ID != f.Segments[i].ID {
					t.Errorf("ID %q differs from %q on the second run", s.ID, f.Segments[i].ID)
				}
			}
		})
	}
}

// A volume of another set is as long as the missing one, but its number tells that
// it is not the missing one under another name.
func TestPrepareNzbInsertsMissingVolumeBesideSmallSet(t *testing.T) {
	part := func(i int) string { return fmt.Sprintf("Rel.part%03d.rar", i) }
	for _, tc := range []struct {
		others []string
		want   int
	}{
		{[]string{"Other.part001.rar"}, 5},
		{[]string{"Other.rar", "Other.r00"}, 5},
		{[]string{"Other.part003.rar"}, 0}, // may be the missing one
		{[]string{"8f3a1c.rar"}, 0},        // no number
		// Too few to be known as RAR, but numbered all the same.
		{[]string{"Other.part235.jpg", "Third.part235.jpg", "Third.part236.jpg"}, 5},
		{[]string{"Other.part003.jpg"}, 0},
	} {
		n := volumeSet(part, 9, 3)
		for _, name := range tc.others {
			n.Files = append(n.Files, volumeFile(name, 5, 1000))
		}
		if got := PrepareNzb(n, true); got != tc.want {
			t.Errorf("beside %v: inserted %d placeholders, want %d", tc.others, got, tc.want)
		}
	}
}

func TestPrepareNzbLeavesOtherReleasesAlone(t *testing.T) {
	part := func(i int) string { return fmt.Sprintf("Rel.part%03d.rar", i) }
	noPar2 := volumeSet(part, 9, 3)
	noPar2.Files = noPar2.Files[:len(noPar2.Files)-1]
	// The volume is there under a name that only PAR2 can restore.
	renamed := volumeSet(part, 9, 3)
	renamed.Files = append(renamed.Files, volumeFile("8f3a1c", 5, 1000))

	for name, n := range map[string]*nzbparser.Nzb{
		"complete":       volumeSet(part, 9),
		"no PAR2":        noPar2,
		"renamed volume": renamed,
		"mostly missing": volumeSet(part, 40, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16),
		"split video":    volumeSet(func(i int) string { return fmt.Sprintf("Film.part%d.mkv", i) }, 9, 3),
		"no r00 by habit": volumeSet(func(i int) string {
			return map[bool]string{true: "Rel.rar", false: fmt.Sprintf("Rel.r%02d", i-1)}[i == 1]
		}, 9),
	} {
		before := len(n.Files)
		if got := PrepareNzb(n, true); got != 0 || len(n.Files) != before {
			t.Errorf("%s: inserted %d placeholders in %d new files", name, got, len(n.Files)-before)
		}
	}
	if n := volumeSet(part, 9, 3); PrepareNzb(n, false) != 0 {
		t.Error("inserted a volume although that was not asked for")
	}
}

func TestPrepareNzbKeepsPictureNames(t *testing.T) {
	n := &nzbparser.Nzb{}
	for i := 1; i <= 6; i++ {
		n.Files = append(n.Files, volumeFile(fmt.Sprintf("Photos.part%d.jpg", i), 3, 1000+i*100))
	}
	PrepareNzb(n, true)
	for i, f := range n.Files {
		if want := fmt.Sprintf("Photos.part%d.jpg", i+1); f.Filename != want {
			t.Errorf("renamed %q to %q", want, f.Filename)
		}
	}
}

type patchSet map[string]bool

func (p patchSet) Has(id string) bool { return p[id] }

// A sibling can list articles past its end. The placeholders copied from those
// never get a patch, and would send a repaired release to repair again.
func TestTrimRebuiltVolumes(t *testing.T) {
	n := volumeSet(func(i int) string { return fmt.Sprintf("Rel.part%03d.rar", i) }, 9, 3)
	PrepareNzb(n, true)
	f := &n.Files[len(n.Files)-1]

	TrimRebuiltVolumes(n, patchSet{})
	if len(f.Segments) != 5 {
		t.Fatalf("an unrepaired volume was cut to %d segments", len(f.Segments))
	}
	patches := patchSet{}
	for _, s := range f.Segments[:4] {
		patches[s.ID] = true
	}
	TrimRebuiltVolumes(n, patches)
	if len(f.Segments) != 4 {
		t.Fatalf("%d segments, want the 4 rebuilt ones", len(f.Segments))
	}
}
