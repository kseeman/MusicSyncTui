package sshserver

import (
	"log/slog"
	"net"
	"time"

	"charm.land/wish/v2"
	"github.com/charmbracelet/ssh"

	"github.com/kseeman/MusicSyncTui/internal/limiter"
	"github.com/kseeman/MusicSyncTui/internal/logging"
)

// Hardening configures the SSH-layer resource caps and rate limits. The zero
// value disables everything (every limit is off when 0), so wiring it is
// purely additive and a misconfigured/empty value never blocks legitimate
// users. The composition root derives it from internal/config.
type Hardening struct {
	// MaxSessions caps concurrent SSH sessions (0 = unlimited). Over-cap
	// sessions get a clear message and a non-zero exit; a session ending
	// frees a slot.
	MaxSessions int
	// ConnBurst is the per-client-IP connection burst (0 = no rate limit).
	ConnBurst int
	// ConnPerMinute is the per-IP sustained connection rate.
	ConnPerMinute int
	// Now is the limiter clock (default time.Now). Tests inject a fake for
	// deterministic burst/refill assertions.
	Now limiter.Clock
	// Logger receives WARN lines for every rejection (cap full / rate
	// limited). nil is coalesced to a no-op.
	Logger *slog.Logger
}

// hostIP extracts the bare client IP from an ssh session's remote address so
// the per-IP limiter keys on the host, not host:port (every new connection has
// a fresh ephemeral port).
func hostIP(a net.Addr) string {
	if a == nil {
		return "unknown"
	}
	if h, _, err := net.SplitHostPort(a.String()); err == nil {
		return h
	}
	return a.String()
}

// hardeningMiddleware builds a wish.Middleware that enforces, per accepted SSH
// session (post-auth, so it can write a human-readable reason before closing):
//
//  1. a per-client-IP connection rate limit (token bucket, deterministic
//     clock), and
//  2. a global concurrent-session cap (counting semaphore) released when the
//     session handler returns.
//
// Both are skipped when their config is 0, so the middleware is a transparent
// pass-through unless limits are configured. Rejections write a one-line
// message to the session, set a non-zero exit code, and log at WARN.
func hardeningMiddleware(h Hardening) wish.Middleware {
	log := logging.Or(h.Logger).With("component", "sshserver")

	var ipLimiter *limiter.KeyedLimiter
	if h.ConnBurst > 0 {
		// Refill is expressed per minute in config; the limiter works in
		// tokens/second. Idle per-IP buckets are reaped after 10 min so a
		// scan of many source IPs cannot grow memory unbounded.
		ipLimiter = limiter.NewKeyedLimiter(
			float64(h.ConnBurst),
			float64(h.ConnPerMinute)/60.0,
			10*time.Minute,
			h.Now,
		)
	}
	sessionCap := limiter.NewCap(h.MaxSessions)

	return func(next ssh.Handler) ssh.Handler {
		return func(s ssh.Session) {
			ip := hostIP(s.RemoteAddr())

			// 1. Per-IP connection rate limit.
			if ipLimiter != nil && !ipLimiter.Allow(ip) {
				log.Warn("ssh connection rejected: per-IP rate limit",
					"ip", ip, "burst", h.ConnBurst, "per_min", h.ConnPerMinute)
				_, _ = s.Write([]byte("Too many connections from your address — slow down and retry shortly.\r\n"))
				_ = s.Exit(1)
				return
			}

			// 2. Concurrent session cap.
			if !sessionCap.Acquire() {
				log.Warn("ssh session rejected: at max-sessions cap",
					"ip", ip, "cap", sessionCap.Max(), "in_use", sessionCap.InUse())
				_, _ = s.Write([]byte("The server is at capacity — please try again in a moment.\r\n"))
				_ = s.Exit(1)
				return
			}
			defer sessionCap.Release()

			next(s)
		}
	}
}
