package gitx

import (
	"runtime"
	"sync"
)

// ParallelChecks はリポジトリごとの読み取りを並列化し、全件の終了を待つ。
// 巨大な workspace でも Git の同時起動数を抑える。結果は呼び出し側で index 順に判定する。
func ParallelChecks(count int, check func(int)) {
	if count == 1 {
		check(0)
		return
	}
	var wait sync.WaitGroup
	gate := make(chan struct{}, min(runtime.NumCPU(), 10))
	for i := range count {
		gate <- struct{}{}
		wait.Go(func() {
			defer func() { <-gate }()
			check(i)
		})
	}
	wait.Wait()
}
