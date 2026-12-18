package chain

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMatchSubscribeFiltersMatchesTorrentLabels(t *testing.T) {
	sub := &SubscribeRecord{
		Name:    "示例番剧",
		Type:    domain.MediaTypeTV,
		Season:  1,
		Include: "动画",
		Exclude: "禁转",
	}
	parsed := &domain.ParsedMedia{
		Title:       "Sample Anime",
		BeginSeason: intPtr(1),
	}

	okTor := domain.TorrentInfo{
		Title:       "Sample Anime S01 2026 1080p BluRay x265 10bit-TestGroup",
		Description: "示例番剧 第一季 [01-12Fin]",
		Labels:      []string{"官方", "中字", "动画", "完结"},
	}
	if ok, reason := matchSubscribeFilters(sub, okTor, parsed); !ok {
		t.Fatalf("带「动画」标签的种子应通过订阅 Include，实际被拒: %s", reason)
	}

	noLabelTor := okTor
	noLabelTor.Labels = []string{"官方", "中字"}
	if ok, _ := matchSubscribeFilters(sub, noLabelTor, parsed); ok {
		t.Fatal("缺少「动画」标签且标题副标题均不含动画时应被订阅 Include 拒绝")
	}

	excludedTor := okTor
	excludedTor.Labels = []string{"动画", "禁转"}
	if ok, _ := matchSubscribeFilters(sub, excludedTor, parsed); ok {
		t.Fatal("带「禁转」标签的种子应被订阅 Exclude 拒绝")
	}
}
