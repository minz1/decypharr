package usenet

import "sync"

func each(count int, panicked func(int), work func(int)) {
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			defer func() {
				if recover() != nil {
					panicked(i)
				}
			}()
			work(i)
		})
	}
	wg.Wait()
}
