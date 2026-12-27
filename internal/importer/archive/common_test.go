package archive

import (
	"context"
	"testing"

	"github.com/kipsilabs/altmount/internal/compressed"
	"github.com/kipsilabs/altmount/internal/config"
	metapb "github.com/kipsilabs/altmount/internal/metadata/proto"
)

// seg builds a SegmentData covering [0, size-1].
func seg(id string, size int64) *metapb.SegmentData {
	return &metapb.SegmentData{Id: id, StartOffset: 0, EndOffset: size - 1, SegmentSize: size}
}

// TestValidateSegmentIntegrityUsesPackedSize documents that the shared validator
// compares segment coverage against PackedSize, not the (possibly larger) unpacked
// Size. This is required for COMPRESSED archives (e.g. 7z): segments carry the packed
// stream, so a compressed file legitimately has coverage == PackedSize < Size. The
// stricter "coverage must equal declared Size" rule applies only to stored RAR sets
// and lives in the rar package, where compressed files are rejected upstream.
func TestValidateSegmentIntegrityUsesPackedSize(t *testing.T) {
	tests := []struct {
		name    string
		content Content
		wantErr bool
	}{
		{
			name: "compressed file: coverage matches PackedSize despite larger Size",
			content: Content{
				Size:       1000, // unpacked (decompressed) size
				PackedSize: 800,  // compressed stream size
				Segments:   []*metapb.SegmentData{seg("a@x", 800)},
			},
			wantErr: false,
		},
		{
			name: "packed stream under-covered fails",
			content: Content{
				Size:       1000,
				PackedSize: 800,
				Segments:   []*metapb.SegmentData{seg("a@x", 400)}, // 50% of packed missing
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSegmentIntegrity(context.Background(), tt.content)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected nil, got %v", err)
			}
		})
	}
}

func TestCanUnpackOnOpen(t *testing.T) {
	if config.MaxUnpackMB != compressed.MaxFileSize>>20 {
		t.Error("the highest configurable limit is not what can be unpacked")
	}
	video := 50
	cfg := &config.Config{Import: config.ImportConfig{MaxUnpackVideoSizeMB: &video}}
	const limit = 2 << 30
	for _, tc := range []struct {
		name         string
		packed, size int64
		want         bool
	}{
		{"page.jpg", 10, 20, true},
		{"page.jpg", limit, limit, true},
		{"page.jpg", 10, limit + 1, false},
		{"page.jpg", limit + 1, 20, false},
		{"sample.mkv", 50 << 20, 50 << 20, true},
		{"movie.mkv", 10, 50<<20 + 1, false},
		{"empty.jpg", 0, 0, false},
		{"disc.ISO", 10, 20, false},
		{"inner.zip", 10, 20, false},
		{"inner.r05", 10, 20, false},
		{"inner.7z", 10, 20, false},
	} {
		if got := CanUnpackOnOpen(cfg.GetImportUnpackLimits(), tc.name, tc.packed, tc.size); got != tc.want {
			t.Errorf("CanUnpackOnOpen(%q, %d, %d) = %v", tc.name, tc.packed, tc.size, got)
		}
	}
}
