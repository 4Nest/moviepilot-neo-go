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
		StrmOutputDir:     "/media/strm2",
		DefaultEmbyServer: "Emby",
		EffectiveMappings: []strm.SyncMapping{
			{ID: "dir-1", Name: "Movies", StrmDir: "/media/strm2/movies", Enabled: true},
			{ID: "dir-2", Name: "Shows", StrmDir: "/media/strm2/tv", Enabled: true},
			{ID: "custom-1", Name: "ShowA", StrmDir: "/media/strm2-ext/ShowA", Enabled: true, EmbyServer: "Emby2"},
			{ID: "custom-2", Name: "ShowB", StrmDir: "/media/strm2-ext/ShowB", Enabled: true, EmbyServer: "Emby2"},
		},
	}

	emby := resolveStrmServerScope(rtCfg, "Emby")
	if emby.All || emby.Server != "Emby" || len(emby.Mappings) != 2 {
		t.Fatalf("Emby 作用域应命中 2 条默认归属映射: %+v", emby)
	}
	if !reflect.DeepEqual(emby.Roots, []string{"/media/strm2"}) {
		t.Fatalf("Emby 根目录应为 strm 输出目录: %v", emby.Roots)
	}
	if len(emby.Partitions) != len(strm.DefaultLibraryPartitions) || emby.Partitions[0] != strm.DefaultLibraryPartitions[0] {
		t.Fatalf("Emby 应使用默认子库分区: %v", emby.Partitions)
	}

	other := resolveStrmServerScope(rtCfg, "emby2") // 大小写不敏感
	if other.Server != "emby2" || len(other.Mappings) != 2 {
		t.Fatalf("Emby2 作用域应命中 2 条映射: %+v", other)
	}
	if !reflect.DeepEqual(other.Roots, []string{"/media/strm2-ext"}) {
		t.Fatalf("Emby2 根目录应为 /media/strm2-ext: %v", other.Roots)
	}
	wantParts := map[string]bool{"ShowA": true, "ShowB": true, "其他": true}
	if len(other.Partitions) != 3 {
		t.Fatalf("Emby2 分区数量应为 3: %v", other.Partitions)
	}
	for _, p := range other.Partitions {
		if !wantParts[p] {
			t.Fatalf("Emby2 分区异常: %v", other.Partitions)
		}
	}

	unknown := resolveStrmServerScope(rtCfg, "Missing")
	if unknown.All || len(unknown.Mappings) != 0 || len(unknown.Roots) != 0 {
		t.Fatalf("未知服务器应返回空作用域: %+v", unknown)
	}
}

func TestResolveStrmServerScopeSingleCustomRoot(t *testing.T) {
	rtCfg := StrmRuntimeConfig{
		StrmOutputDir:     "/media/strm2",
		DefaultEmbyServer: "Emby",
		EffectiveMappings: []strm.SyncMapping{
			{ID: "dir-1", StrmDir: "/media/strm2/movies", Enabled: true},
			{ID: "custom-1", StrmDir: "/media/strm2-ext/ShowA", Enabled: true, EmbyServer: "Emby2"},
		},
	}
	scope := resolveStrmServerScope(rtCfg, "Emby2")
	if !reflect.DeepEqual(scope.Roots, []string{"/media/strm2-ext/ShowA"}) {
		t.Fatalf("单条自定义映射根目录应取该映射目录: %v", scope.Roots)
	}
	if !reflect.DeepEqual(scope.Partitions, []string{"ShowA"}) {
		t.Fatalf("单目录作用域分区应取目录 basename 且不再追加「其他」: %v", scope.Partitions)
	}
}

func TestResolveStrmServerScopeDoesNotPromoteSharedDefaultRoot(t *testing.T) {
	rtCfg := StrmRuntimeConfig{
		StrmOutputDir:     "/media/strm2",
		DefaultEmbyServer: "Emby",
		EffectiveMappings: []strm.SyncMapping{
			{ID: "d1", StrmDir: "/media/strm2/movies", Enabled: true},
			{ID: "d2", StrmDir: "/media/strm2/tv", Enabled: true},
			{ID: "o1", StrmDir: "/media/strm2/other", Enabled: true, EmbyServer: "Emby2"},
		},
	}
	scope := resolveStrmServerScope(rtCfg, "Emby")
	if reflect.DeepEqual(scope.Roots, []string{"/media/strm2"}) {
		t.Fatalf("默认根下存在其他服务器的映射时严禁把 scope.Roots 提升为整个 defaultRoot: %v", scope.Roots)
	}
	want := []string{"/media/strm2/movies", "/media/strm2/tv"}
	if !reflect.DeepEqual(scope.Roots, want) {
		t.Fatalf("应退回本服务器自己的目录根: got=%v want=%v", scope.Roots, want)
	}
}
