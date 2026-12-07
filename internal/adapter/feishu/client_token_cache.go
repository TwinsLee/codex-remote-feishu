package feishu

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

const maxLarkRejectedTokens = 4096

var (
	larkTokenCacheOnce   sync.Once
	sharedLarkTokenCache = newLarkTokenCache(time.Now, func() time.Time { return time.Now().Round(0) })
)

type larkTokenDeadline struct{ monotonic, wall time.Time }

type larkTokenEntry struct {
	value string
	larkTokenDeadline
}

type larkRejectedToken struct {
	appID string
	hash  [sha256.Size]byte
}

// SDK keys include app and token kind, but omit the issuer. Ambiguous app IDs
// bypass caching, allowing Domain changes without ever sharing issuer tokens.
type larkTokenCache struct {
	mu           sync.Mutex
	entries      map[string]larkTokenEntry
	issuers      map[string]string
	bypass       map[string]bool
	rejected     map[larkRejectedToken]larkTokenDeadline
	monotonicNow func() time.Time
	wallNow      func() time.Time
}

func newLarkTokenCache(monotonicNow, wallNow func() time.Time) *larkTokenCache {
	return &larkTokenCache{
		entries: make(map[string]larkTokenEntry), issuers: make(map[string]string),
		bypass: make(map[string]bool), rejected: make(map[larkRejectedToken]larkTokenDeadline),
		monotonicNow: monotonicNow, wallNow: wallNow,
	}
}

func (c *larkTokenCache) deadline(ttl time.Duration) larkTokenDeadline {
	return larkTokenDeadline{c.monotonicNow().Add(ttl), c.wallNow().Round(0).Add(ttl)}
}

func (c *larkTokenCache) expired(deadline larkTokenDeadline) bool {
	return !c.monotonicNow().Before(deadline.monotonic) || !c.wallNow().Round(0).Before(deadline.wall)
}

func (c *larkTokenCache) rejectionExpired(deadline larkTokenDeadline) bool {
	// Unlike cached tokens, rejections must survive until BOTH clocks agree.
	// A suspend or a wall-clock adjustment cannot allow a delayed stale Set.
	return !c.monotonicNow().Before(deadline.monotonic) && !c.wallNow().Round(0).Before(deadline.wall)
}

func (c *larkTokenCache) Get(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", nil
	}
	if c.bypass[larkTokenKeyAppID(key)] || c.expired(entry.larkTokenDeadline) {
		delete(c.entries, key)
		return "", nil
	}
	return entry.value, nil
}

func (c *larkTokenCache) Set(_ context.Context, key, value string, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	appID := larkTokenKeyAppID(key)
	if c.bypass[appID] {
		return nil
	}
	rejected := larkRejectedToken{appID, sha256.Sum256([]byte(value))}
	if deadline, ok := c.rejected[rejected]; ok {
		if !c.rejectionExpired(deadline) {
			return nil
		}
		delete(c.rejected, rejected)
	}
	c.entries[key] = larkTokenEntry{value, c.deadline(ttl)}
	return nil
}

func (c *larkTokenCache) registerIssuer(appID, issuer string) {
	issuer = strings.TrimRight(normalizeLarkEndpoint(issuer), "/")
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous, ok := c.issuers[appID]; ok && previous != issuer {
		c.disableApp(appID)
	}
	c.issuers[appID] = issuer
}

func (c *larkTokenCache) disableApp(appID string) {
	c.bypass[appID] = true
	for key := range c.entries {
		if larkTokenKeyAppID(key) == appID {
			delete(c.entries, key)
		}
	}
}

// Compare the bearer actually rejected, so a late response cannot delete a
// replacement. Hash tombstones also stop delayed SDK Set calls reviving it.
func (c *larkTokenCache) reject(appID, token string) {
	if token == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if larkTokenKeyAppID(key) == appID && entry.value == token {
			delete(c.entries, key)
		}
	}
	for token, deadline := range c.rejected {
		if c.rejectionExpired(deadline) {
			delete(c.rejected, token)
		}
	}
	if len(c.rejected) >= maxLarkRejectedTokens {
		// Do not forget a live rejection merely to stay bounded. Bypass this app
		// instead; its existing tombstones can then be dropped safely.
		c.disableApp(appID)
		for token := range c.rejected {
			if token.appID == appID {
				delete(c.rejected, token)
			}
		}
		return
	}
	c.rejected[larkRejectedToken{appID, sha256.Sum256([]byte(token))}] = c.deadline(2 * time.Hour)
}

func larkTokenKeyAppID(key string) string {
	if appID, ok := strings.CutPrefix(key, "app_access_token-"); ok {
		return appID
	}
	for _, prefix := range []string{"tenant_access_token:app_secret:", "tenant_access_token:client_assertion:"} {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			appID, _, _ := strings.Cut(rest, ":")
			return appID
		}
	}
	return ""
}
