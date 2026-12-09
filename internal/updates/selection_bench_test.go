package updates

import (
	"fmt"
	"testing"
	"zekumo/internal/repo"
)

func BenchmarkReleaseSelection(b *testing.B) {
	for _, n := range []int{16, 128, 256} {
		b.Run(fmt.Sprintf("ascending_%d", n), func(b *testing.B) {
			fixture := make([]repo.Release, n)
			for i := range fixture {
				fixture[i] = repo.Release{ID: int64(i + 1), Version: fmt.Sprintf("1.%d.0", i), RolloutPercent: 100}
			}
			work := make([]repo.Release, n)
			b.ReportAllocs()
			for b.Loop() {
				copy(work, fixture)
				got := pickRelease(work, "fixture-device")
				if got == nil || got.ID != int64(n) {
					b.Fatal("wrong selected version")
				}
			}
		})
	}
}
