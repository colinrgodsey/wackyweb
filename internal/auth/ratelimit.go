package auth

import (
	"sync"
	"time"
)

// LoginLimiter rate-limits failed login attempts both per client IP and globally across
// all addresses:
//   - Per-IP: once an address reaches maxFailures, it is locked out with capped
//     exponential backoff before it may try again.
//   - Global: once total failed attempts across all addresses exceed
//     globalMaxFailuresPerMin within globalWindow, all login attempts are slowed down
//     with capped exponential backoff so distributed IP-rotating attacks cannot
//     brute-force the token.
type LoginLimiter struct {
	mu                sync.Mutex
	attempts          map[string]*attemptState
	globalTimes       []time.Time
	globalLockedUntil time.Time
	globalTrips       int
}

type attemptState struct {
	failures    int
	lockedUntil time.Time
	lastSeen    time.Time
}

const (
	maxFailures             = 5
	lockoutBase             = 10 * time.Second
	lockoutCap              = 5 * time.Minute
	maxTrackedIPs           = 10000
	staleEntryAge           = 30 * time.Minute
	globalWindow            = time.Minute
	globalMaxFailuresPerMin = 30
	globalLockoutBase       = 5 * time.Second
	globalLockoutCap        = 2 * time.Minute
)

// NewLoginLimiter returns an empty limiter.
func NewLoginLimiter() *LoginLimiter {
	return &LoginLimiter{attempts: make(map[string]*attemptState)}
}

// Allowed reports whether addr may attempt a login right now.
func (l *LoginLimiter) Allowed(addr string) bool {
	return l.RetryAfter(addr) <= 0
}

// RetryAfter returns the remaining lockout duration for addr (the maximum of any per-IP
// lockout and any active global slowdown), or 0 if allowed now.
func (l *LoginLimiter) RetryAfter(addr string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	var rem time.Duration
	if l.globalLockedUntil.After(now) {
		rem = l.globalLockedUntil.Sub(now)
	}
	if st, ok := l.attempts[addr]; ok && st.lockedUntil.After(now) {
		if ipRem := st.lockedUntil.Sub(now); ipRem > rem {
			rem = ipRem
		}
	}
	return rem
}

// Fail records a failed attempt from addr, applying both per-IP exponential backoff and
// the global per-minute failure cap across all addresses. Returns addr's updated failure count.
func (l *LoginLimiter) Fail(addr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()

	// Update per-IP state.
	if len(l.attempts) >= maxTrackedIPs {
		l.reapLocked(now)
	}
	st, ok := l.attempts[addr]
	if !ok {
		st = &attemptState{}
		l.attempts[addr] = st
	}
	st.lastSeen = now
	st.failures++
	if st.failures >= maxFailures {
		shift := st.failures - maxFailures
		if shift > 8 { // guard against an absurd shift amount from a very long-lived attacker
			shift = 8
		}
		backoff := lockoutBase * time.Duration(uint64(1)<<uint(shift))
		if backoff > lockoutCap {
			backoff = lockoutCap
		}
		st.lockedUntil = now.Add(backoff)
	}

	// Update global sliding-window failure counter across all addresses.
	cutoff := now.Add(-globalWindow)
	kept := l.globalTimes[:0]
	for _, ts := range l.globalTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	l.globalTimes = append(kept, now)
	if len(l.globalTimes) >= globalMaxFailuresPerMin {
		shift := l.globalTrips
		if shift > 6 {
			shift = 6
		}
		l.globalTrips++
		backoff := globalLockoutBase * time.Duration(uint64(1)<<uint(shift))
		if backoff > globalLockoutCap {
			backoff = globalLockoutCap
		}
		if until := now.Add(backoff); until.After(l.globalLockedUntil) {
			l.globalLockedUntil = until
		}
	} else if len(l.globalTimes) == 1 && now.After(l.globalLockedUntil) {
		// Reset global escalation after a quiet minute.
		l.globalTrips = 0
	}

	return st.failures
}

// Succeed clears any recorded per-IP failures for addr.
func (l *LoginLimiter) Succeed(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, addr)
}

func (l *LoginLimiter) reapLocked(now time.Time) {
	for ip, st := range l.attempts {
		if now.After(st.lockedUntil) && now.Sub(st.lastSeen) > staleEntryAge {
			delete(l.attempts, ip)
		}
	}
	if len(l.attempts) < maxTrackedIPs {
		return
	}
	var oldestIP string
	var oldestTime time.Time
	for ip, st := range l.attempts {
		if oldestIP == "" || st.lastSeen.Before(oldestTime) {
			oldestIP = ip
			oldestTime = st.lastSeen
		}
	}
	if oldestIP != "" {
		delete(l.attempts, oldestIP)
	}
}
