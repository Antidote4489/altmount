package filesystem

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kipsilabs/altmount/internal/importer/parser"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
	"github.com/kipsilabs/altmount/internal/testsupport/fakepool"
)

// Sequential reads must keep working past the articles fetched by the first one.
func TestReadAcrossArticles(t *testing.T) {
	client := fakepool.New()
	var data []byte
	var segs []*metapb.SegmentData
	for i := range 20 {
		chunk := bytes.Repeat([]byte{byte(i)}, 100)
		id := fmt.Sprintf("across-%d@test", i)
		client.SetBehavior(id, fakepool.SegmentBehavior{Bytes: chunk})
		segs = append(segs, &metapb.SegmentData{Id: id, EndOffset: 99, SegmentSize: 100})
		data = append(data, chunk...)
	}
	pm := &fsFakePoolManager{client: client}
	ufs := NewUsenetFileSystem(context.Background(), pm, []parser.ParsedFile{{Filename: "f", Size: 2000, Segments: segs}}, 1, nil, 0, nil)
	dfs := NewDecryptingFileSystem(context.Background(), pm, []DecryptingFileEntry{{Filename: "f", Segments: segs, DecryptedSize: 2000}}, 1, 0, nil)
	for name, open := range map[string]func(string) (fs.File, error){"usenet": ufs.Open, "decrypting": dfs.Open} {
		t.Run(name, func(t *testing.T) {
			f, err := open("f")
			require.NoError(t, err)
			defer f.Close()
			got, err := io.ReadAll(f)
			require.NoError(t, err)
			require.True(t, bytes.Equal(data, got))
		})
	}
}
