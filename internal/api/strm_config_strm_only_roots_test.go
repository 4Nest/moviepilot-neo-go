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
			{Name: "StrmOnlyEmby", StrmOnly: true},
		},
		EffectiveMappings: []strm.SyncMapping{
			{Name: "a", EmbyServer: "StrmOnlyEmby", StrmDir: "/media/strm-extra/demo", Enabled: true},
			{Name: "b", EmbyServer: "", StrmDir: "/media/strm-primary/tv", Enabled: true},
			{Name: "c", EmbyServer: "StrmOnlyEmby", StrmDir: "/media/strm-extra/demo/", Enabled: true},
			{Name: "d", EmbyServer: "StrmOnlyEmby", StrmDir: "/media/strm-extra/off", Enabled: false},
			{Name: "e", EmbyServer: "Emby", StrmDir: "/media/strm-primary/movies", Enabled: true},
		},
	}
	got := StrmOnlyMappingRoots(cfg)
	want := []string{"/media/strm-extra/demo"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("StrmOnlyMappingRoots=%v want=%v", got, want)
	}
}
