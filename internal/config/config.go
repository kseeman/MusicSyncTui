// Package config loads MusicSyncTui configuration from environment variables
// and command-line flags, falling back to sane defaults.
//
// Precedence (lowest to highest): built-in defaults -> environment variables
// -> command-line flags. Environment variables are read first to seed the
// flag defaults, so an explicitly passed flag always wins over the
// corresponding env var.
package config

import (
	"flag"
	"os"
	"strconv"
)

// Default values for every configurable field.
const (
	DefaultSSHListenAddr  = ":23234"
	DefaultSSHHostKeyPath = "./.ssh/musicsync_ed25519"
	DefaultHTTPListenAddr = ":8000"
	DefaultPublicHostname = "localhost"

	// Logging.
	DefaultLogLevel  = "info" // debug|info|warn|error
	DefaultLogFormat = "text" // text|json

	// Resource caps (0 = unlimited). Defaults are generous for a homelab
	// single-binary deployment but bound the worst case (one mpv+ffmpeg per
	// active room is the real cost; listeners are 192kbps egress each).
	DefaultMaxRooms            = 50
	DefaultMaxListenersPerRoom = 100
	DefaultMaxSSHSessions      = 200

	// Rate limits (0 = disabled).
	//
	// SSH connections are limited per client IP: a small burst then a slow
	// sustained rate stops a single host hammering the accept loop. New-room
	// creation is limited globally: room spin-up is the expensive operation
	// (spawns mpv+ffmpeg) so it is throttled server-wide.
	DefaultSSHConnBurst        = 5  // tokens (burst) per IP
	DefaultSSHConnPerMinute    = 30 // sustained new conns/min per IP
	DefaultRoomCreateBurst     = 10 // tokens (burst) server-wide
	DefaultRoomCreatePerMinute = 20 // sustained new rooms/min server-wide
)

// Environment variable names.
const (
	EnvSSHListenAddr  = "MUSICSYNC_SSH_ADDR"
	EnvSSHHostKeyPath = "MUSICSYNC_SSH_HOST_KEY"
	EnvHTTPListenAddr = "MUSICSYNC_HTTP_ADDR"
	EnvPublicHostname = "MUSICSYNC_PUBLIC_HOST"
	EnvNavidromeURL   = "MUSICSYNC_NAVIDROME_URL"
	EnvNavidromeUser  = "MUSICSYNC_NAVIDROME_USER"
	EnvNavidromePass  = "MUSICSYNC_NAVIDROME_PASS"

	EnvLogLevel  = "MUSICSYNC_LOG_LEVEL"
	EnvLogFormat = "MUSICSYNC_LOG_FORMAT"

	EnvMaxRooms            = "MUSICSYNC_MAX_ROOMS"
	EnvMaxListenersPerRoom = "MUSICSYNC_MAX_LISTENERS_PER_ROOM"
	EnvMaxSSHSessions      = "MUSICSYNC_MAX_SSH_SESSIONS"

	EnvSSHConnBurst        = "MUSICSYNC_SSH_CONN_BURST"
	EnvSSHConnPerMinute    = "MUSICSYNC_SSH_CONN_PER_MIN"
	EnvRoomCreateBurst     = "MUSICSYNC_ROOM_CREATE_BURST"
	EnvRoomCreatePerMinute = "MUSICSYNC_ROOM_CREATE_PER_MIN"
)

// Config holds all runtime configuration for musicsyncd.
type Config struct {
	// SSHListenAddr is the address the Wish SSH server binds to.
	SSHListenAddr string
	// SSHHostKeyPath is where the ed25519 host key is read from or generated.
	SSHHostKeyPath string
	// HTTPListenAddr is the address the audio fan-out HTTP server binds to.
	HTTPListenAddr string
	// PublicHostname is the externally reachable host used to build the
	// stream URLs shown to listeners (without scheme or port).
	PublicHostname string

	// NavidromeURL is the base URL of the Navidrome/Subsonic server.
	NavidromeURL string
	// NavidromeUser is the Subsonic username.
	NavidromeUser string
	// NavidromePass is the Subsonic password.
	NavidromePass string

	// LogLevel is the minimum log level: debug|info|warn|error.
	LogLevel string
	// LogFormat is the log encoding: text|json.
	LogFormat string

	// MaxRooms caps concurrently active rooms (0 = unlimited).
	MaxRooms int
	// MaxListenersPerRoom caps the audio HTTP fan-out per room (0 = unlimited).
	MaxListenersPerRoom int
	// MaxSSHSessions caps concurrent SSH sessions (0 = unlimited).
	MaxSSHSessions int

	// SSHConnBurst is the per-IP SSH connection burst size (0 = no limit).
	SSHConnBurst int
	// SSHConnPerMinute is the per-IP sustained SSH connection rate.
	SSHConnPerMinute int
	// RoomCreateBurst is the server-wide new-room burst size (0 = no limit).
	RoomCreateBurst int
	// RoomCreatePerMinute is the server-wide sustained new-room rate.
	RoomCreatePerMinute int
}

// envOr returns the value of environment variable key, or def if it is unset
// or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envIntOr returns the integer value of environment variable key, or def if it
// is unset, empty or not a valid integer (a malformed value falls back to the
// default rather than failing the whole load — a single bad cap must not stop
// the server booting).
func envIntOr(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// Load builds a Config from defaults, environment variables and the supplied
// command-line arguments (typically os.Args[1:]). Flags override environment
// variables, which override the built-in defaults.
func Load(args []string) (*Config, error) {
	// Seed every default from the environment (or the built-in default) so a
	// flag left unset transparently keeps the env-derived value.
	c := &Config{
		SSHListenAddr:  envOr(EnvSSHListenAddr, DefaultSSHListenAddr),
		SSHHostKeyPath: envOr(EnvSSHHostKeyPath, DefaultSSHHostKeyPath),
		HTTPListenAddr: envOr(EnvHTTPListenAddr, DefaultHTTPListenAddr),
		PublicHostname: envOr(EnvPublicHostname, DefaultPublicHostname),
		NavidromeURL:   os.Getenv(EnvNavidromeURL),
		NavidromeUser:  os.Getenv(EnvNavidromeUser),
		NavidromePass:  os.Getenv(EnvNavidromePass),

		LogLevel:  envOr(EnvLogLevel, DefaultLogLevel),
		LogFormat: envOr(EnvLogFormat, DefaultLogFormat),

		MaxRooms:            envIntOr(EnvMaxRooms, DefaultMaxRooms),
		MaxListenersPerRoom: envIntOr(EnvMaxListenersPerRoom, DefaultMaxListenersPerRoom),
		MaxSSHSessions:      envIntOr(EnvMaxSSHSessions, DefaultMaxSSHSessions),

		SSHConnBurst:        envIntOr(EnvSSHConnBurst, DefaultSSHConnBurst),
		SSHConnPerMinute:    envIntOr(EnvSSHConnPerMinute, DefaultSSHConnPerMinute),
		RoomCreateBurst:     envIntOr(EnvRoomCreateBurst, DefaultRoomCreateBurst),
		RoomCreatePerMinute: envIntOr(EnvRoomCreatePerMinute, DefaultRoomCreatePerMinute),
	}

	fs := flag.NewFlagSet("musicsyncd", flag.ContinueOnError)
	fs.StringVar(&c.SSHListenAddr, "ssh-addr", c.SSHListenAddr, "SSH server listen address")
	fs.StringVar(&c.SSHHostKeyPath, "ssh-host-key", c.SSHHostKeyPath, "path to the ed25519 SSH host key (generated if missing)")
	fs.StringVar(&c.HTTPListenAddr, "http-addr", c.HTTPListenAddr, "HTTP audio fan-out listen address")
	fs.StringVar(&c.PublicHostname, "public-host", c.PublicHostname, "public hostname used in listener stream URLs")
	fs.StringVar(&c.NavidromeURL, "navidrome-url", c.NavidromeURL, "Navidrome/Subsonic base URL")
	fs.StringVar(&c.NavidromeUser, "navidrome-user", c.NavidromeUser, "Navidrome/Subsonic username")
	fs.StringVar(&c.NavidromePass, "navidrome-pass", c.NavidromePass, "Navidrome/Subsonic password")
	fs.StringVar(&c.LogLevel, "log-level", c.LogLevel, "log level: debug|info|warn|error")
	fs.StringVar(&c.LogFormat, "log-format", c.LogFormat, "log format: text|json")
	fs.IntVar(&c.MaxRooms, "max-rooms", c.MaxRooms, "max concurrent rooms (0 = unlimited)")
	fs.IntVar(&c.MaxListenersPerRoom, "max-listeners-per-room", c.MaxListenersPerRoom, "max audio listeners per room (0 = unlimited)")
	fs.IntVar(&c.MaxSSHSessions, "max-ssh-sessions", c.MaxSSHSessions, "max concurrent SSH sessions (0 = unlimited)")
	fs.IntVar(&c.SSHConnBurst, "ssh-conn-burst", c.SSHConnBurst, "per-IP SSH connection burst (0 = no rate limit)")
	fs.IntVar(&c.SSHConnPerMinute, "ssh-conn-per-min", c.SSHConnPerMinute, "per-IP sustained SSH connections/minute")
	fs.IntVar(&c.RoomCreateBurst, "room-create-burst", c.RoomCreateBurst, "server-wide new-room burst (0 = no rate limit)")
	fs.IntVar(&c.RoomCreatePerMinute, "room-create-per-min", c.RoomCreatePerMinute, "server-wide sustained new rooms/minute")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return c, nil
}
