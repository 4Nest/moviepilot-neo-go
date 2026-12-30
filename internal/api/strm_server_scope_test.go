package api

import (
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestResolveStrmServerScopeAll(t *testing.T) {
	scope := resolveStrmServerScope(StrmRuntimeConfig{}, "")
	if !scope.All || len(scope.Mappings) != 0 {
		t.Fatalf("空 server 应返回 All 作用域: %+v", scope)
	}
}

func TestResolveStrmServerScopeByServer(t *testing.T) {
	rtCfg := StrmRuntimeConfig{
		StrmOutputDir:    "/downloads6/strm",
		DefaultEmbyServer: "Emby",
		EffectiveMappings: []strm.SyncMapping{
			{ID: "dir-1", Name: "电影", StrmDir: "/downloads6/strm/电影", Enabled: true},
			{ID: "dir-2", Name: "电视剧", StrmDir: "/downloads6/strm/电视剧", Enabled: true},
			{ID: "custom-1", Name: "日本AV", StrmDir: "/downloads6/strmav/日本AV", Enabled: true, EmbyServer: "PornEmby"},
			{ID: "custom-2", Name: "动漫原创", StrmDir: "/downloads6/strmav/动漫原创", Enabled: true, EmbyServer: "PornEmby"},
		},
	}

	emby := resolveStrmServerScope(rtCfg, "Emby")
	if emby.All || emby.Server != "Emby" || len(emby.Mappings) != 2 {
		t.Fatalf("Emby 作用域应命中 2 条默认归属映射: %+v", emby)
	}
	if !reflect.DeepEqual(emby.Roots, []string{"/downloads6/strm"}) {
		t.Fatalf("Emby 根目录应为 strm 输出目录: %v", emby.Roots)
	}
	if len(emby.Partitions) != len(strm.DefaultLibraryPartitions) || emby.Partitions[0] != strm.DefaultLibraryPartitions[0] {
		t.Fatalf("Emby 应使用默认子库分区: %v", emby.Partitions)
	}

	porn := resolveStrmServerScope(rtCfg, "pornemby") // 大小写不敏感
	if porn.Server != "pornemby" || len(porn.Mappings) != 2 {
		t.Fatalf("PornEmby 作用域应命中 2 条映射: %+v", porn)
	}
	if !reflect.DeepEqual(porn.Roots, []string{"/downloads6/strmav"}) {
		t.Fatalf("PornEmby 根目录应为 /downloads6/strmav: %v", porn.Roots)
	}
	wantParts := map[string]bool{"日本AV": true, "动漫原创": true, "其他": true}
	if len(porn.Partitions) != 3 {
		t.Fatalf("PornEmby 分区数量应为 3: %v", porn.Partitions)
	}
	for _, p := range porn.Partitions {
		if !wantParts[p] {
			t.Fatalf("PornEmby 分区异常: %v", porn.Partitions)
		}
	}

	unknown := resolveStrmServerScope(rtCfg, "Missing")
	if unknown.All || len(unknown.Mappings) != 0 || len(unknown.Roots) != 0 {
		t.Fatalf("未知服务器应返回空作用域: %+v", unknown)
	}
}

func TestResolveStrmServerScopeSingleCustomRoot(t *testing.T) {
	rtCfg := StrmRuntimeConfig{
		StrmOutputDir:     "/downloads6/strm",
		DefaultEmbyServer: "Emby",
		EffectiveMappings: []strm.SyncMapping{
			{ID: "dir-1", StrmDir: "/downloads6/strm/电影", Enabled: true},
			{ID: "custom-1", StrmDir: "/downloads6/strmav/日本AV", Enabled: true, EmbyServer: "PornEmby"},
		},
	}
	scope := resolveStrmServerScope(rtCfg, "PornEmby")
	if !reflect.DeepEqual(scope.Roots, []string{"/downloads6/strmav/日本AV"}) {
		t.Fatalf("单条自定义映射根目录应取该映射目录: %v", scope.Roots)
	}
	if len(scope.Partitions) != 2 || scope.Partitions[len(scope.Partitions)-1] != "其他" {
		t.Fatalf("单目录作用域分区应含该目录名与「其他」: %v", scope.Partitions)
	}
}
