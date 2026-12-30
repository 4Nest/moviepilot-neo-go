package cloudkit

import (
	"context"
	"sync"
)

// FetchRemainingPagesConcurrent 在已拉取首页并获知总条目数 total 后，
// 使用有界并发 Worker Pool 并发拉取剩余页 [startPage .. lastPage]，并按页序回传或聚合。
// workers <= 1 时降级为顺序拉取。
func FetchRemainingPagesConcurrent[T any](
	ctx context.Context,
	startPage, totalPages, workers int,
	fetchPage func(ctx context.Context, page int) ([]T, error),
) ([][]T, error) {
	if totalPages <= startPage {
		return nil, nil
	}
	count := totalPages - startPage
	results := make([][]T, count)
	if workers <= 1 || count == 1 {
		for i := 0; i < count; i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pageItems, err := fetchPage(ctx, startPage+i)
			if err != nil {
				return nil, err
			}
			results[i] = pageItems
		}
		return results, nil
	}
	if workers > count {
		workers = count
	}
	if workers > 8 {
		workers = 8
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, count)
	for i := 0; i < count; i++ {
		jobs <- i
	}
	close(jobs)

	var (
		wg          sync.WaitGroup
		errMu       sync.Mutex
		firstErr    error
		firstErrSet bool
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				items, err := fetchPage(runCtx, startPage+idx)
				if err != nil {
					errMu.Lock()
					if !firstErrSet {
						firstErr = err
						firstErrSet = true
						cancel()
					}
					errMu.Unlock()
					return
				}
				results[idx] = items
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}
