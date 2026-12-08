package auth

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultLoginRateWindow      = 15 * time.Minute
	defaultLoginMaxPerIP        = 20
	defaultLoginMaxPerUsername  = 5
	defaultLoginRateMaxTracked  = 4096
)

// LoginRateLimiter provides sliding-window per-IP and per-username brute-force protection
// for POST /login. Only failed login attempts consume quota, and successful login clears
// the per-username failure counter.
type LoginRateLimiter struct {
	Window         time.Duration
	MaxPerIP       int
	MaxPerUsername int
	MaxTracked     int
	NowFunc        func() time.Time

	mu        sync.Mutex
	byIP      map[string][]time.Time
	byUser    map[string][]time.Time
}

// NewLoginRateLimiter constructs a LoginRateLimiter with sensible homelab defaults.
func NewLoginRateLimiter() *LoginRateLimiter {
	return &LoginRateLimiter{
		Window:         defaultLoginRateWindow,
		MaxPerIP:       defaultLoginMaxPerIP,
		MaxPerUsername: defaultLoginMaxPerUsername,
		MaxTracked:     defaultLoginRateMaxTracked,
		NowFunc:        time.Now,
		byIP:           make(map[string][]time.Time),
		byUser:         make(map[string][]time.Time),
	}
}

func (l *LoginRateLimiter) now() time.Time {
	if l != nil && l.NowFunc != nil {
		return l.NowFunc()
	}
	return time.Now()
}

func (l *LoginRateLimiter) window() time.Duration {
	if l != nil && l.Window > 0 {
		return l.Window
	}
	return defaultLoginRateWindow
}

func (l *LoginRateLimiter) maxPerIP() int {
	if l != nil && l.MaxPerIP > 0 {
		return l.MaxPerIP
	}
	return defaultLoginMaxPerIP
}

func (l *LoginRateLimiter) maxPerUser() int {
	if l != nil && l.MaxPerUsername > 0 {
		return l.MaxPerUsername
	}
	return defaultLoginMaxPerUsername
}

func (l *LoginRateLimiter) maxTracked() int {
	if l != nil && l.MaxTracked > 0 {
		return l.MaxTracked
	}
	return defaultLoginRateMaxTracked
}

// Check reports whether a login attempt from ip for username is currently allowed.
// When allowed is false, retryAfter indicates how long until the oldest failure expires.
func (l *LoginRateLimiter) Check(ip, username string) (allowed bool, retryAfter time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	win := l.window()
	cutoff := now.Add(-win)

	ip = strings.TrimSpace(ip)
	userKey := strings.ToLower(strings.TrimSpace(username))

	l.mu.Lock()
	defer l.mu.Unlock()

	var wait time.Duration
	if ip != "" {
		hits := pruneWindow(l.byIP[ip], cutoff)
		if len(hits) == 0 {
			delete(l.byIP, ip)
		} else {
			l.byIP[ip] = hits
			if len(hits) >= l.maxPerIP() {
				if d := hits[0].Add(win).Sub(now); d > wait {
					wait = d
				}
			}
		}
	}
	if userKey != "" {
		hits := pruneWindow(l.byUser[userKey], cutoff)
		if len(hits) == 0 {
			delete(l.byUser, userKey)
		} else {
			l.byUser[userKey] = hits
			if len(hits) >= l.maxPerUser() {
				if d := hits[0].Add(win).Sub(now); d > wait {
					wait = d
				}
			}
		}
	}

	if wait > 0 {
		return false, wait
	}
	return true, 0
}

// RecordFailure records a failed login attempt against both ip and username.
func (l *LoginRateLimiter) RecordFailure(ip, username string) {
	if l == nil {
		return
	}
	now := l.now()
	cutoff := now.Add(-l.window())
	ip = strings.TrimSpace(ip)
	userKey := strings.ToLower(strings.TrimSpace(username))

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.byIP == nil {
		l.byIP = make(map[string][]time.Time)
	}
	if l.byUser == nil {
		l.byUser = make(map[string][]time.Time)
	}

	maxKeys := l.maxTracked()
	if ip != "" {
		if _, exists := l.byIP[ip]; !exists && len(l.byIP) >= maxKeys {
			evictExpiredOrOldest(l.byIP, cutoff, maxKeys)
		}
		hits := append(pruneWindow(l.byIP[ip], cutoff), now)
		l.byIP[ip] = hits
	}
	if userKey != "" {
		if _, exists := l.byUser[userKey]; !exists && len(l.byUser) >= maxKeys {
			evictExpiredOrOldest(l.byUser, cutoff, maxKeys)
		}
		hits := append(pruneWindow(l.byUser[userKey], cutoff), now)
		l.byUser[userKey] = hits
	}
}

// ResetUsername clears the per-username failure counter after a successful login.
func (l *LoginRateLimiter) ResetUsername(username string) {
	if l == nil {
		return
	}
	userKey := strings.ToLower(strings.TrimSpace(username))
	if userKey == "" {
		return
	}
	l.mu.Lock()
	delete(l.byUser, userKey)
	l.mu.Unlock()
}

func pruneWindow(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	if idx >= len(ts) {
		return nil
	}
	out := make([]time.Time, len(ts)-idx)
	copy(out, ts[idx:])
	return out
}

func evictExpiredOrOldest(m map[string][]time.Time, cutoff time.Time, maxKeys int) {
	var oldestKey string
	var oldestTime time.Time
	for k, v := range m {
		pruned := pruneWindow(v, cutoff)
		if len(pruned) == 0 {
			delete(m, k)
			continue
		}
		m[k] = pruned
		last := pruned[len(pruned)-1]
		if oldestKey == "" || last.Before(oldestTime) {
			oldestKey = k
			oldestTime = last
		}
	}
	if len(m) >= maxKeys && oldestKey != "" {
		delete(m, oldestKey)
	}
}
