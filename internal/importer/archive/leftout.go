package archive

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// LeftOut collects the compressed files that cannot be unpacked on open and are
// left out of an import, so that the rest of the archive can still be imported. It
// travels in the context; without one such a file fails its archive.
type LeftOut struct {
	mu    sync.Mutex
	names []string
}

type leftOutCtxKey struct{}

func WithLeftOut(ctx context.Context, l *LeftOut) context.Context {
	return context.WithValue(ctx, leftOutCtxKey{}, l)
}

// LeftOutFrom returns nil if nothing may be left out.
func LeftOutFrom(ctx context.Context) *LeftOut {
	l, _ := ctx.Value(leftOutCtxKey{}).(*LeftOut)
	return l
}

// Add records names. An import may look at the same archive more than once.
func (l *LeftOut) Add(names ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, name := range names {
		if !slices.Contains(l.names, name) {
			l.names = append(l.names, name)
		}
	}
}

// Note tells the user what is missing. It is empty if nothing was left out.
func (l *LeftOut) Note() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch n := len(l.names); n {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("Imported without %q, which is compressed and cannot be unpacked", l.names[0])
	default:
		return fmt.Sprintf("Imported without %d files that are compressed and cannot be unpacked: %q and %d more", n, l.names[0], n-1)
	}
}

// IsSidecar reports whether a file only accompanies the content of a release.
func IsSidecar(name string) bool {
	payload, known := partialExt(name)
	return known && !payload
}
