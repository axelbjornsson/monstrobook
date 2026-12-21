package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

const maxCachedPrincipals = 1024

type cachedAPIKey struct {
	user      db.User
	expiresAt time.Time
}

// principalCache caches active user and API-key rows in memory to avoid 1–2
// SQLite lookups on every authenticated request (including every DirectPlay
// audio byte-range chunk). Cleared automatically on any users or apiKeys write.
type principalCache struct {
	mu      sync.RWMutex
	version uint64
	users   map[string]db.User
	apiKeys map[string]cachedAPIKey
}

func newPrincipalCache() *principalCache {
	return &principalCache{
		users:   make(map[string]db.User),
		apiKeys: make(map[string]cachedAPIKey),
	}
}

func (c *principalCache) onDBWrite(_ context.Context, table, _ string) {
	switch table {
	case "users", "":
		c.mu.Lock()
		c.version++
		clear(c.users)
		clear(c.apiKeys)
		c.mu.Unlock()
	case "apikeys":
		c.mu.Lock()
		c.version++
		clear(c.apiKeys)
		c.mu.Unlock()
	}
}

func (c *principalCache) getUser(id string) (db.User, bool, uint64) {
	if c == nil {
		return db.User{}, false, 0
	}
	c.mu.RLock()
	ver := c.version
	u, ok := c.users[id]
	c.mu.RUnlock()
	return u, ok, ver
}

func (c *principalCache) setUser(id string, u db.User, startVersion uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != startVersion {
		return
	}
	if len(c.users) >= maxCachedPrincipals {
		clear(c.users)
	}
	c.users[id] = u
}

func (c *principalCache) getAPIKey(id string) (cachedAPIKey, bool, uint64) {
	if c == nil {
		return cachedAPIKey{}, false, 0
	}
	c.mu.RLock()
	ver := c.version
	k, ok := c.apiKeys[id]
	c.mu.RUnlock()
	return k, ok, ver
}

func (c *principalCache) setAPIKey(id string, k cachedAPIKey, startVersion uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != startVersion {
		return
	}
	if len(c.apiKeys) >= maxCachedPrincipals {
		clear(c.apiKeys)
	}
	c.apiKeys[id] = k
}

// Authenticate resolves the credential of r to its active user. The
// credential is a bearer token or the ?token= query parameter: an access
// token (type "access" with non-zero exp) or an API key. Refresh and legacy
// typeless/non-expiring tokens are not accepted. A failure is ErrExpired for an
// expired token; every other message is for logs and socket auth only.
func (s *Service) Authenticate(r *http.Request) (*Principal, error) {
	now := time.Now()
	claims, err := parse(s.secret, requestToken(r), now)
	if err != nil {
		return nil, err
	}
	if !claims.isAPIKey() && !claims.isBearerAccess() {
		return nil, errInvalidToken
	}
	var user db.User
	if claims.isAPIKey() {
		cached, ok, startVer := s.cache.getAPIKey(claims.KeyID)
		if ok {
			if !cached.expiresAt.IsZero() && !cached.expiresAt.After(now) {
				return nil, errors.New("auth: expired API key")
			}
			return NewPrincipal(cached.user), nil
		}
		var expiresAt time.Time
		user, expiresAt, err = s.apiKeyUser(r.Context(), claims.KeyID)
		if err == nil {
			s.cache.setAPIKey(claims.KeyID, cachedAPIKey{user: user, expiresAt: expiresAt}, startVer)
		}
	} else {
		cached, ok, startVer := s.cache.getUser(claims.UserID)
		if ok {
			return NewPrincipal(cached), nil
		}
		user, err = s.userByIDOrOldID(r.Context(), claims.UserID)
		if err != nil || !user.IsActive {
			err = errNoUser
		} else {
			s.cache.setUser(claims.UserID, user, startVer)
		}
	}
	if err != nil {
		return nil, err
	}
	return NewPrincipal(user), nil
}

// Middleware authenticates every request with Authenticate, answers 401 when
// that fails and otherwise runs next with the principal in the context.
func (s *Service) Middleware(next http.Handler) http.Handler {
	return httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		principal, err := s.Authenticate(r)
		if err != nil {
			return errUnauthorized
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), principal)))
		return nil
	})
}

// requestToken is the bearer token of the Authorization header, else ?token=.
func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); len(h) >= 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return r.URL.Query().Get("token")
}

// apiKeyUser resolves an API key to its owner and expiry. The key must be
// active and unexpired and so must its owner. Expired keys are only refused:
// upstream deactivates them in a separate job, never while authenticating.
func (s *Service) apiKeyUser(ctx context.Context, keyID string) (db.User, time.Time, error) {
	key, err := s.APIKey(ctx, keyID)
	if err != nil || !key.IsActive || db.Val(key.UserID) == "" {
		return db.User{}, time.Time{}, errors.New("auth: invalid API key")
	}
	if !key.ExpiresAt.IsZero() && !key.ExpiresAt.After(time.Now()) {
		return db.User{}, time.Time{}, errors.New("auth: expired API key")
	}
	user, err := s.userByID(ctx, *key.UserID)
	if err != nil || !user.IsActive {
		return db.User{}, time.Time{}, errors.New("auth: inactive or missing API key user")
	}
	return user, key.ExpiresAt.Time, nil
}
