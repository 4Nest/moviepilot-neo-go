package api

import (
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestStrmOnlyMappingRoots(t *testing.T) {
	cfg := StrmRuntimeConfig{
		EmbyServers: []StrmEmbyServerOption{
			{Name: "Emby", StrmOnly: false},
			{Name: "PornEmby", StrmOnly: true},
		},
		EffectiveMappings: []strm.SyncMapping{
			{Name: "a", EmbyServer: "PornEmby", StrmDir: "/downloads6/strmav/国产原创", Enabled: true},
			{Name: "b", EmbyServer: "", StrmDir: "/downloads6/strm/国产剧", Enabled: true},
			{Name: "c", EmbyServer: "PornEmby", StrmDir: "/downloads6/strmav/国产原创/", Enabled: true},
			{Name: "d", EmbyServer: "PornEmby", StrmDir: "/downloads6/strmav/off", Enabled: false},
			{Name: "e", EmbyServer: "Emby", StrmDir: "/downloads6/strm/欧美剧", Enabled: true},
		},
	}
	got := StrmOnlyMappingRoots(cfg)
	want := []string{"/downloads6/strmav/国产原创"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("StrmOnlyMappingRoots=%v want=%v", got, want)
	}
}
