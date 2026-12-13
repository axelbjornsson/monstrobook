package auth

import (
	"maps"
	"net/http"
	"sync"
	"time"

	"monstrobook/internal/httpx"

	"golang.org/x/time/rate"
)

type limiterClient struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

// limiter is a per-IP token bucket: a burst of max requests, refilled at max
// per window (the practical limit of upstream's fixed window). A zero max or
// window disables it.
type limiter struct {
	max    int
	window time.Duration

	mu      sync.Mutex
	clients map[string]*limiterClient // guarded by mu
	swept   time.Time                 // guarded by mu
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, clients: map[string]*limiterClient{}, swept: time.Now()}
}

const maxLimiterClients = 10000

// allow spends one token of ip's bucket.
func (l *limiter) allow(ip string) bool {
	if l.max <= 0 || l.window <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.swept) >= l.window {
		l.swept = now
		// A full bucket is what a new client gets, so forgetting it changes nothing.
		maps.DeleteFunc(l.clients, func(_ string, c *limiterClient) bool {
			return c.lim.TokensAt(now) >= float64(c.lim.Burst())
		})
	}
	c := l.clients[ip]
	if c == nil {
		if len(l.clients) >= maxLimiterClients {
			var oldestIP string
			var oldestSeen time.Time
			first := true
			for k, entry := range l.clients {
				if first || entry.lastSeen.Before(oldestSeen) {
					oldestIP = k
					oldestSeen = entry.lastSeen
					first = false
				}
			}
			if !first {
				delete(l.clients, oldestIP)
			}
		}
		c = &limiterClient{
			lim: rate.NewLimiter(rate.Limit(float64(l.max)/l.window.Seconds()), l.max),
		}
		l.clients[ip] = c
	}
	c.lastSeen = now
	return c.lim.AllowN(now, 1)
}

// wrap answers 429 {"error": message} to a client over its limit, else runs h.
func (l *limiter) wrap(h httpx.Handler, message string) httpx.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !l.allow(httpx.ClientIP(r)) {
			return jsonError(w, r, http.StatusTooManyRequests, message)
		}
		return h(w, r)
	}
}
