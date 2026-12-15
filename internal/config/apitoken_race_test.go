package config

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestAPITokenConcurrentReadWriteNoRace(t *testing.T) {
	boot := &BootstrapConfig{APIToken: "init_tok"}
	mgr := NewManager(boot, nil)
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _, _, _ = mgr.UpdateEnv(ctx, map[string]any{
					"API_TOKEN": fmt.Sprintf("tok_%d_%d", id, j),
				})
			}
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = boot.GetAPIToken()
				_, _ = mgr.EnvProjection(ctx, true)
			}
		}()
	}
	wg.Wait()
	if boot.GetAPIToken() == "" {
		t.Fatalf("并发读写后 API_TOKEN 不应为空")
	}
}
