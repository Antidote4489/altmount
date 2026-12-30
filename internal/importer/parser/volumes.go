package parser

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/javi11/nzbparser"

	"github.com/kipsilabs/altmount/internal/holes"
	"github.com/kipsilabs/altmount/internal/importer/parser/fileinfo"
	"github.com/kipsilabs/altmount/internal/importer/rarname"
)

const (
	// minVolumeEvidence is how many volumes a set needs before its names and
	// sizes say anything about a missing one.
	minVolumeEvidence = 4
	// volumeSizeTolerance is how far the encoded sizes of equal volumes differ.
	volumeSizeTolerance = 0.02
)

// threeDigitSuffix keeps names like "Film.2020" from counting as volumes.
var threeDigitSuffix = regexp.MustCompile(`\.\d{3}$`)

// PrepareNzb makes the file list of n fit for import: clean names, the .rar
// extension of disguised volumes, and placeholders for articles that the NZB does
// not list. With volumes it also adds the volumes that are missing altogether, for
// PAR2 to rebuild. It returns the number of placeholders inserted.
//
// The importer and the PAR2 repair must both use it: patches are stored under the
// IDs of the placeholders.
func PrepareNzb(n *nzbparser.Nzb, volumes bool) int {
	if n == nil {
		return 0
	}
	SanitizeNzbFilenames(n)
	inserted := InsertSegmentGapPlaceholders(n)
	restoreRarVolumeNames(n)
	if volumes {
		inserted += insertMissingVolumes(n)
	}
	return inserted
}

func encodedBytes(f nzbparser.NzbFile) (total int) {
	for _, s := range f.Segments {
		total += s.Bytes
	}
	return total
}

// restoreRarVolumeNames renames the volumes of a RAR set posted under another
// extension (name.part001.jpg) to .rar before anything is downloaded, so that the
// availability check knows them as one archive. Only volumes all have the same size;
// pictures or chapters do not. What this misses is found by content later, see
// fileinfo.GetFileInfos.
func restoreRarVolumeNames(n *nzbparser.Nzb) {
	sets := make(map[string][]int)
	for i, f := range n.Files {
		ext := strings.ToLower(filepath.Ext(f.Filename))
		_, scheme, _, ok := rarname.PostedVolume(f.Filename)
		if !ok || scheme != rarname.SchemePart || len(f.Segments) == 0 || ext == ".rar" || ext == ".par2" || ext == ".zip" ||
			fileinfo.IsVideoFile(f.Filename) || fileinfo.IsKnownMediaExtension(f.Filename) {
			continue
		}
		key := strings.ToLower(partToken.ReplaceAllString(f.Filename, ""))
		sets[key] = append(sets[key], i)
	}
	for _, members := range sets {
		if len(members) < minVolumeEvidence {
			continue
		}
		sizes := make([]int, len(members))
		for i, m := range members {
			sizes[i] = encodedBytes(n.Files[m])
		}
		slices.Sort(sizes)
		median := float64(sizes[len(sizes)/2])
		odd := 0
		for _, size := range sizes {
			if diff := float64(size) - median; diff > volumeSizeTolerance*median || -diff > volumeSizeTolerance*median {
				odd++
			}
		}
		if odd > max(1, len(members)/10) { // the last volume is shorter
			continue
		}
		for _, m := range members {
			f := &n.Files[m]
			f.Filename = strings.TrimSuffix(f.Filename, filepath.Ext(f.Filename)) + ".rar"
		}
	}
}

// partToken is the volume number in name.partNN.<ext>.
var partToken = regexp.MustCompile(`(?i)\.part\d+(\.[a-z0-9]+)$`)

// insertMissingVolumes adds a file of placeholders for every volume that the
// numbering of a set skips. A missing last volume leaves no gap and is not noticed.
func insertMissingVolumes(n *nzbparser.Nzb) int {
	type setKey struct {
		base   string
		scheme rarname.Scheme
	}
	sets := make(map[setKey]map[int]int) // volume number -> file index
	var keys []setKey
	var loose []int
	strays := make(map[int][]int) // volume number -> file indexes, for sets too small to judge
	hasPar2 := false
	for i, f := range n.Files {
		if fileinfo.IsPar2File(f.Filename) {
			hasPar2 = true
			continue
		}
		base, isVolume := rarname.SetKey(f.Filename)
		scheme, num, numbered := rarname.VolumeNumber(f.Filename)
		if !isVolume || !numbered || scheme == rarname.SchemeNumeric && !threeDigitSuffix.MatchString(f.Filename) {
			// Too few to be known as RAR volumes (see restoreRarVolumeNames), but
			// name.part235.jpg is numbered all the same.
			if _, _, num, ok := rarname.PostedVolume(f.Filename); ok && !isVolume {
				strays[num] = append(strays[num], i)
			} else {
				loose = append(loose, i)
			}
			continue
		}
		key := setKey{base, scheme}
		if sets[key] == nil {
			sets[key] = make(map[int]int)
			keys = append(keys, key)
		}
		if _, dup := sets[key][num]; !dup {
			sets[key][num] = i
		}
	}
	if !hasPar2 {
		return 0
	}
	for _, key := range keys {
		if len(sets[key]) < minVolumeEvidence {
			for num, i := range sets[key] {
				if len(sets[key]) == 1 && key.scheme == rarname.SchemeRoll && num == 0 {
					loose = append(loose, i) // a lone .rar has no number
				} else {
					strays[num] = append(strays[num], i)
				}
			}
		}
	}

	inserted := 0
	for _, key := range keys {
		set := sets[key]
		if len(set) < minVolumeEvidence {
			continue
		}
		var numbers, counts []int
		for num, i := range set {
			numbers = append(numbers, num)
			counts = append(counts, len(n.Files[i].Segments))
		}
		slices.Sort(numbers)
		slices.Sort(counts)
		segments := counts[len(counts)/2]
		start := 1
		if key.scheme == rarname.SchemeRoll {
			start = 0
		}
		last := numbers[len(numbers)-1]
		var missing []int
		for num := start; num < last && len(missing) < last; num++ {
			if _, ok := set[num]; !ok {
				missing = append(missing, num)
			}
		}
		if key.scheme == rarname.SchemeRoll && len(missing) == 1 && missing[0] == 1 {
			continue // some sets go from .rar straight to .r01
		}
		if !gapWithinBounds(len(missing), last-start+1) {
			continue
		}
		// A file as long as a volume may be the missing one under another name,
		// which PAR2 restores without a repair. A volume with another number is not.
		asLong := func(i int) bool { return len(n.Files[i].Segments) == segments }
		if segments == 0 || slices.ContainsFunc(loose, asLong) ||
			slices.ContainsFunc(missing, func(num int) bool { return slices.ContainsFunc(strays[num], asLong) }) {
			continue
		}
		var sibling nzbparser.NzbFile
		for _, num := range numbers {
			if f := n.Files[set[num]]; len(f.Segments) == segments {
				sibling = f
				break
			}
		}
		if sibling.Filename == "" {
			continue
		}
		for _, num := range missing {
			f := missingVolume(sibling, key.scheme, num)
			n.Files = append(n.Files, f)
			inserted += len(f.Segments)
		}
	}
	return inserted
}

// missingVolume returns volume num of the set of sibling, with placeholders of the
// same sizes.
func missingVolume(sibling nzbparser.NzbFile, scheme rarname.Scheme, num int) nzbparser.NzbFile {
	ext := filepath.Ext(sibling.Filename)
	stem := strings.TrimSuffix(sibling.Filename, ext)
	// oldName is what the subject has too, whatever extension the file was posted with.
	oldName, newName, newExt := sibling.Filename, "", ""
	switch scheme {
	case rarname.SchemePart:
		dot := strings.LastIndex(stem, ".")
		width := len(stem) - dot - len(".part")
		oldName, newName, newExt = stem, fmt.Sprintf("%s%0*d", stem[:dot+len(".part")], width, num), ext
	case rarname.SchemeNumeric:
		newName = fmt.Sprintf("%s.%03d", stem, num)
	default:
		newName = stem + ".rar"
		if num > 0 {
			newName = fmt.Sprintf("%s.%c%02d", stem, 'r'+rune((num-1)/100), (num-1)%100)
		}
	}

	f := sibling
	f.Filename = newName + newExt
	f.Basefilename = ""
	f.FileHash = ""
	f.Subject = strings.ReplaceAll(sibling.Subject, oldName, newName)
	if f.Subject == sibling.Subject {
		f.Subject = fmt.Sprintf("%q yEnc (1/%d)", f.Filename, len(sibling.Segments))
	}
	f.Segments = make(nzbparser.NzbSegments, len(sibling.Segments))
	salt := fmt.Sprintf("vol%d-%s", num, sibling.Segments[0].ID)
	for i, s := range sibling.Segments {
		f.Segments[i] = nzbparser.NzbSegment{Number: i + 1, Bytes: s.Bytes, ID: holes.PlaceholderID(i+1, salt)}
	}
	return f
}

// TrimRebuiltVolumes drops the placeholders after the last rebuilt article of a
// volume that insertMissingVolumes added. They were copied from a sibling that lists
// articles past its end, so no repair ever fills them.
func TrimRebuiltVolumes(n *nzbparser.Nzb, patches interface{ Has(messageID string) bool }) {
	for i := range n.Files {
		f := &n.Files[i]
		if slices.ContainsFunc(f.Segments, func(s nzbparser.NzbSegment) bool { return !holes.IsPlaceholderID(s.ID) }) {
			continue
		}
		for end := len(f.Segments); end > 0; end-- {
			if patches.Has(f.Segments[end-1].ID) {
				f.Segments = f.Segments[:end]
				break
			}
		}
	}
}
