package updates

import (
	"context"
	"log"
	"time"
)

// StartCleanup joins the server lifetime. The worker never scans arbitrary bucket objects.
func (h *Handler) StartCleanup(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			for i := 0; i < 32 && ctx.Err() == nil; i++ {
				work, cancel := context.WithTimeout(ctx, 10*time.Second)
				found, err := h.Artifacts.ReapOne(work, h.Storage.Delete)
				cancel()
				if err != nil {
					if ctx.Err() == nil {
						log.Printf("artifact cleanup: %v", err)
					}
					break
				}
				if !found {
					break
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}
