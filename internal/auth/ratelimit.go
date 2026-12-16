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
	pending  int // requests running on this key, each holding one failure
}

// limiter counts failed requests per key in a token bucket: a burst of max
// failures, refilled at max per window (the practical limit of upstream's
// fixed window). Successful requests cost nothing (upstream
// skipSuccessfulRequests). A zero max or window disables it.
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

// maxLimiterClients caps the tracked keys, so a flood of distinct keys cannot
// grow the map without bound; past the cap the least recently seen key is
// forgotten.
const maxLimiterClients = 10000

func (l *limiter) disabled() bool { return l.max <= 0 || l.window <= 0 }

// bucket returns key's bucket; l.mu must be held.
func (l *limiter) bucket(key string, now time.Time) *rate.Limiter { return l.client(key, now).lim }

// client returns key's entry; l.mu must be held.
func (l *limiter) client(key string, now time.Time) *limiterClient {
	if now.Sub(l.swept) >= l.window {
		l.swept = now
		// A full idle bucket is what a new key gets, so forgetting it changes nothing.
		maps.DeleteFunc(l.clients, func(_ string, c *limiterClient) bool {
			return c.pending == 0 && c.lim.TokensAt(now) >= float64(c.lim.Burst())
		})
	}
	c := l.clients[key]
	if c == nil {
		if len(l.clients) >= maxLimiterClients {
			var oldest string
			var oldestSeen time.Time
			for k, entry := range l.clients {
				if oldest == "" || entry.lastSeen.Before(oldestSeen) {
					oldest, oldestSeen = k, entry.lastSeen
				}
			}
			delete(l.clients, oldest)
		}
		c = &limiterClient{lim: rate.NewLimiter(rate.Limit(float64(l.max)/l.window.Seconds()), l.max)}
		l.clients[key] = c
	}
	c.lastSeen = now
	return c
}

// blocked reports whether key has no failures left in the window.
func (l *limiter) blocked(key string) bool {
	if l.disabled() {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	return l.bucket(key, now).TokensAt(now) < 1
}

// reserve holds one of key's failures while a request runs (upstream counts
// every request first and gives successful ones back). ok is false when none
// is left. done must be called once with whether the request failed: a
// failure is spent, a success is given back. A disabled limiter always allows.
func (l *limiter) reserve(key string) (done func(failed bool), ok bool) {
	if l.disabled() {
		return func(bool) {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	c := l.client(key, now)
	if c.lim.TokensAt(now)-float64(c.pending) < 1 {
		return nil, false
	}
	c.pending++
	return func(failed bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		c.pending--
		if failed {
			c.lim.AllowN(time.Now(), 1)
		}
	}, true
}

// fail spends one of key's failures.
func (l *limiter) fail(key string) {
	if l.disabled() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.bucket(key, now).AllowN(now, 1)
}

// statusWriter records the status a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// limit answers 429 {"error": message} while key has no failures left, else
// runs h. The failure is taken before h runs, so concurrent requests cannot
// all pass on the last one, and given back when h answers below 400
// (express-rate-limit with skipSuccessfulRequests).
func (l *limiter) limit(w http.ResponseWriter, r *http.Request, key, message string, h httpx.Handler) error {
	done, ok := l.reserve(key)
	if !ok {
		return jsonError(w, r, http.StatusTooManyRequests, message)
	}
	sw := &statusWriter{ResponseWriter: w}
	failed := true // a panic counts as a failure and still releases the hold
	defer func() { done(failed) }()
	err := h(sw, r)
	failed = err != nil || sw.status >= http.StatusBadRequest
	return err
}

// localLoginKey is the one process-wide bucket of failed local logins:
// upstream no longer keys on client IP headers, which a client can forge.
const localLoginKey = "local-login"

// wrap limits h on the process-wide login bucket.
func (l *limiter) wrap(h httpx.Handler, message string) httpx.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		return l.limit(w, r, localLoginKey, message, h)
	}
}

// LimitPasswordChange limits failed PATCH /api/me/password requests per
// authenticated user, with the login limits (upstream
// getPasswordChangeRateLimiter).
func (s *Service) LimitPasswordChange(h func(http.ResponseWriter, *http.Request, *Principal) error) func(http.ResponseWriter, *http.Request, *Principal) error {
	return func(w http.ResponseWriter, r *http.Request, me *Principal) error {
		return s.passwords.limit(w, r, me.ID, s.cfg.Auth.RateMessage, func(w http.ResponseWriter, r *http.Request) error {
			return h(w, r, me)
		})
	}
}
