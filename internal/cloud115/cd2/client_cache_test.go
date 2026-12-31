package cd2

import "testing"

func TestClientPathIDCacheUsesNormalizedPathKeys(t *testing.T) {
	c, err := New(Config{Addr: "127.0.0.1:19798", Token: "test-token", Root: "/115open"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	c.remember(&Entry{ID: "fid-1", Path: "/媒体库/Movie.mkv"})
	if got, ok := c.IDByPath("/媒体库/Movie.mkv"); !ok || got != "fid-1" {
		t.Fatalf("IDByPath after remember = %q,%v want fid-1,true", got, ok)
	}
	if got, ok := c.PathByID("fid-1"); !ok || got != "/媒体库/Movie.mkv" {
		t.Fatalf("PathByID = %q,%v want /媒体库/Movie.mkv,true", got, ok)
	}

	c.RememberPath("fid-1", "/媒体库/Renamed.mkv")
	if got, ok := c.IDByPath("/媒体库/Movie.mkv"); ok {
		t.Fatalf("旧路径映射应被清理，仍得到 %q", got)
	}
	if got, ok := c.IDByPath("/媒体库/Renamed.mkv"); !ok || got != "fid-1" {
		t.Fatalf("IDByPath after RememberPath = %q,%v want fid-1,true", got, ok)
	}

	c.updatePath("fid-1", "/媒体库/Moved.mkv")
	if got, ok := c.IDByPath("/媒体库/Moved.mkv"); !ok || got != "fid-1" {
		t.Fatalf("IDByPath after updatePath = %q,%v want fid-1,true", got, ok)
	}
	if got, ok := c.IDByPath("/媒体库/Renamed.mkv"); ok {
		t.Fatalf("旧路径映射应被 updatePath 清理，仍得到 %q", got)
	}

	c.remember(&Entry{ID: "fid-1", Path: "/媒体库/Reobserved.mkv"})
	if got, ok := c.IDByPath("/媒体库/Reobserved.mkv"); !ok || got != "fid-1" {
		t.Fatalf("IDByPath after remember new path = %q,%v want fid-1,true", got, ok)
	}
	if got, ok := c.IDByPath("/媒体库/Moved.mkv"); ok {
		t.Fatalf("remember 新路径后旧路径应被清理，仍得到 %q", got)
	}
}
