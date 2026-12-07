package feishu

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestLarkTokenCacheExpiresOnEitherClock(t *testing.T) {
	for _, clock := range []string{"wall", "monotonic"} {
		t.Run(clock, func(t *testing.T) {
			mono, wall := time.Now(), time.Now().Round(0)
			cache := newLarkTokenCache(func() time.Time { return mono }, func() time.Time { return wall })
			const key = "tenant_access_token:app_secret:clock-app:"
			_ = cache.Set(context.Background(), key, "token", time.Hour)
			if got, _ := cache.Get(context.Background(), key); got != "token" {
				t.Fatalf("fresh token missing: %q", got)
			}
			if clock == "wall" {
				// Suspend-equivalent: monotonic time has barely advanced, wall time has expired.
				wall = wall.Add(time.Hour)
			} else {
				mono = mono.Add(time.Hour)
				wall = wall.Add(-time.Hour)
			}
			if got, _ := cache.Get(context.Background(), key); got != "" {
				t.Fatalf("expired token survived %s deadline: %q", clock, got)
			}
		})
	}
}

func TestLarkTokenCacheBoundsRejectionsWithoutRevivingDiscardedTokens(t *testing.T) {
	now := time.Now()
	cache := newLarkTokenCache(func() time.Time { return now }, func() time.Time { return now })
	for i := 0; i <= maxLarkRejectedTokens; i++ {
		cache.reject("bounded-app", fmt.Sprint(i))
	}
	if len(cache.rejected) > maxLarkRejectedTokens {
		t.Fatalf("unbounded rejection retention: %d", len(cache.rejected))
	}
	const key = "tenant_access_token:app_secret:bounded-app:"
	for _, token := range []string{"0", fmt.Sprint(maxLarkRejectedTokens), "new"} {
		_ = cache.Set(context.Background(), key, token, time.Hour)
		if got, _ := cache.Get(context.Background(), key); got != "" {
			t.Fatalf("exhausted rejection capacity allowed a token back into cache: %q", got)
		}
	}
}

func TestLarkTokenCacheRejectsLateWritesWithoutEvictingReplacement(t *testing.T) {
	cache := newLarkTokenCache(time.Now, time.Now)
	ctx := context.Background()
	const key = "tenant_access_token:app_secret:late-app:"
	const other = "tenant_access_token:app_secret:other-app:"
	_ = cache.Set(ctx, key, "old", time.Hour)
	_ = cache.Set(ctx, other, "old", time.Hour)
	cache.reject("late-app", "old")
	_ = cache.Set(ctx, key, "new", time.Hour)
	cache.reject("late-app", "old")           // a delayed API response for old must not evict new.
	_ = cache.Set(ctx, key, "old", time.Hour) // a slow SDK auth waiter must not revive old.
	if got, _ := cache.Get(ctx, key); got != "new" {
		t.Fatalf("replacement token overwritten/evicted: %q", got)
	}
	if got, _ := cache.Get(ctx, other); got != "old" {
		t.Fatalf("rejection crossed app boundary: %q", got)
	}
}

func TestLarkTokenCacheKeepsRejectionAcrossSuspendAndClockCorrection(t *testing.T) {
	for _, advanced := range []string{"wall", "monotonic"} {
		t.Run(advanced, func(t *testing.T) {
			mono, wall := time.Now(), time.Now().Round(0)
			cache := newLarkTokenCache(func() time.Time { return mono }, func() time.Time { return wall })
			const key = "tenant_access_token:app_secret:paused-app:"
			cache.reject("paused-app", "old")
			if advanced == "wall" {
				wall = wall.Add(3 * time.Hour)
			} else {
				mono = mono.Add(3 * time.Hour)
			}
			_ = cache.Set(context.Background(), key, "old", time.Hour)
			if got, _ := cache.Get(context.Background(), key); got != "" {
				t.Fatalf("one clock discarded a live rejection and revived token: %q", got)
			}
		})
	}
}

func TestLarkTokenCacheBypassesAmbiguousIssuer(t *testing.T) {
	cache := newLarkTokenCache(time.Now, time.Now)
	ctx := context.Background()
	const key = "tenant_access_token:app_secret:same-app:"
	cache.registerIssuer("same-app", "https://issuer.example/")
	_ = cache.Set(ctx, key, "first", time.Hour)
	cache.registerIssuer("same-app", "https://ISSUER.example")
	if got, _ := cache.Get(ctx, key); got != "first" {
		t.Fatalf("equivalent issuer disabled cache: %q", got)
	}
	cache.registerIssuer("same-app", "https://other.example")
	if got, _ := cache.Get(ctx, key); got != "" {
		t.Fatalf("cross-issuer token leaked: %q", got)
	}
	_ = cache.Set(ctx, key, "second", time.Hour)
	if got, _ := cache.Get(ctx, key); got != "" {
		t.Fatalf("ambiguous issuer repopulated cache: %q", got)
	}
}
