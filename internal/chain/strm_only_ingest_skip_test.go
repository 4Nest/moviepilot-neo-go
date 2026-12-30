package chain

import (
	"context"
	"testing"
)

func TestIsStrmOnlyRootPath(t *testing.T) {
	c := &SubscribeChain{deps: SubscribeChainDeps{
		StrmOnlyRootsProvider: func(context.Context) []string { return []string{"/media/strm-extra/demo"} },
	}}
	if !c.isStrmOnlyRootPath(context.Background(), "/media/strm-extra/demo/a/b.strm") {
		t.Fatal("strm_only 根目录下的 STRM 应被跳过")
	}
	if c.isStrmOnlyRootPath(context.Background(), "/media/strm-primary/tv/a.strm") {
		t.Fatal("普通 STRM 根目录不应被跳过")
	}
	if c.isStrmOnlyRootPath(context.Background(), "/media/strm-extra/demo2/a.strm") {
		t.Fatal("前缀相似但不是子路径不应被跳过")
	}
	if c.isStrmOnlyRootPath(context.Background(), "") {
		t.Fatal("空路径不应被跳过")
	}
}
