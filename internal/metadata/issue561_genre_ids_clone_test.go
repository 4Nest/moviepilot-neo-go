package metadata

import (
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue561_CloneAndMergeMediaInfoPreserveEmptyGenreIDs(t *testing.T) {
	empty := domain.MediaInfo{Title: "无题材作品", GenreIDs: []int{}}
	clonedEmpty := cloneMediaInfo(empty)
	if clonedEmpty.GenreIDs == nil || len(clonedEmpty.GenreIDs) != 0 {
		t.Fatalf("cloneMediaInfo must preserve non-nil empty GenreIDs, got %#v", clonedEmpty.GenreIDs)
	}

	unknown := domain.MediaInfo{Title: "未知题材作品", GenreIDs: nil}
	clonedUnknown := cloneMediaInfo(unknown)
	if clonedUnknown.GenreIDs != nil {
		t.Fatalf("cloneMediaInfo must keep nil GenreIDs as nil, got %#v", clonedUnknown.GenreIDs)
	}

	nonEmpty := domain.MediaInfo{Title: "动漫作品", GenreIDs: []int{16, 18}}
	clonedNonEmpty := cloneMediaInfo(nonEmpty)
	if !slices.Equal(clonedNonEmpty.GenreIDs, []int{16, 18}) {
		t.Fatalf("cloneMediaInfo GenreIDs mismatch: %#v", clonedNonEmpty.GenreIDs)
	}

	// DiscoverItem -> MediaInfo 保留三态
	dEmpty := DiscoverItem{Title: "发现无题材", GenreIDs: []int{}}
	if m := dEmpty.ToMediaInfo(); m.GenreIDs == nil || len(m.GenreIDs) != 0 {
		t.Fatalf("DiscoverItem.ToMediaInfo must preserve non-nil empty GenreIDs, got %#v", m.GenreIDs)
	}
	if cp := cloneDiscoverItem(dEmpty); cp.GenreIDs == nil || len(cp.GenreIDs) != 0 {
		t.Fatalf("cloneDiscoverItem must preserve non-nil empty GenreIDs, got %#v", cp.GenreIDs)
	}
	dUnknown := DiscoverItem{Title: "发现未知题材", GenreIDs: nil}
	if m := dUnknown.ToMediaInfo(); m.GenreIDs != nil {
		t.Fatalf("DiscoverItem.ToMediaInfo must keep nil GenreIDs, got %#v", m.GenreIDs)
	}

	// mergeMediaInfo: dst 未知 + src 已知空列表 -> 保留空列表；dst 已知空列表 + src 有题材 -> 补齐有题材
	dst := &domain.MediaInfo{Title: "豆瓣条目", GenreIDs: nil}
	mergeMediaInfo(dst, &domain.MediaInfo{GenreIDs: []int{}})
	if dst.GenreIDs == nil || len(dst.GenreIDs) != 0 {
		t.Fatalf("mergeMediaInfo should propagate known empty GenreIDs to nil dst, got %#v", dst.GenreIDs)
	}
	mergeMediaInfo(dst, &domain.MediaInfo{GenreIDs: []int{16}})
	if !slices.Equal(dst.GenreIDs, []int{16}) {
		t.Fatalf("mergeMediaInfo should upgrade empty dst with non-empty src, got %#v", dst.GenreIDs)
	}
}
