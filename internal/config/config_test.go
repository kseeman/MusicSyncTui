package config

import "testing"

func TestLoadDefaults(t *testing.T) {
	// No env vars set, no flags: every field should be its built-in default.
	for _, k := range []string{
		EnvSSHListenAddr, EnvSSHHostKeyPath, EnvHTTPListenAddr,
		EnvPublicHostname, EnvNavidromeURL, EnvNavidromeUser, EnvNavidromePass,
	} {
		t.Setenv(k, "")
	}

	c, err := Load(nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if c.SSHListenAddr != DefaultSSHListenAddr {
		t.Errorf("SSHListenAddr = %q, want %q", c.SSHListenAddr, DefaultSSHListenAddr)
	}
	if c.SSHHostKeyPath != DefaultSSHHostKeyPath {
		t.Errorf("SSHHostKeyPath = %q, want %q", c.SSHHostKeyPath, DefaultSSHHostKeyPath)
	}
	if c.HTTPListenAddr != DefaultHTTPListenAddr {
		t.Errorf("HTTPListenAddr = %q, want %q", c.HTTPListenAddr, DefaultHTTPListenAddr)
	}
	if c.PublicHostname != DefaultPublicHostname {
		t.Errorf("PublicHostname = %q, want %q", c.PublicHostname, DefaultPublicHostname)
	}
	if c.NavidromeURL != "" || c.NavidromeUser != "" || c.NavidromePass != "" {
		t.Errorf("Navidrome creds should be empty by default, got %q/%q/%q",
			c.NavidromeURL, c.NavidromeUser, c.NavidromePass)
	}
}

func TestLoadEnvOverride(t *testing.T) {
	t.Setenv(EnvSSHListenAddr, ":2222")
	t.Setenv(EnvHTTPListenAddr, ":9000")
	t.Setenv(EnvNavidromeURL, "http://nav.local")
	t.Setenv(EnvNavidromeUser, "alice")
	t.Setenv(EnvNavidromePass, "secret")

	c, err := Load(nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if c.SSHListenAddr != ":2222" {
		t.Errorf("SSHListenAddr = %q, want %q", c.SSHListenAddr, ":2222")
	}
	if c.HTTPListenAddr != ":9000" {
		t.Errorf("HTTPListenAddr = %q, want %q", c.HTTPListenAddr, ":9000")
	}
	if c.NavidromeURL != "http://nav.local" {
		t.Errorf("NavidromeURL = %q, want %q", c.NavidromeURL, "http://nav.local")
	}
	if c.NavidromeUser != "alice" || c.NavidromePass != "secret" {
		t.Errorf("Navidrome creds = %q/%q, want alice/secret", c.NavidromeUser, c.NavidromePass)
	}
	// An unset env var must still fall back to its default.
	if c.SSHHostKeyPath != DefaultSSHHostKeyPath {
		t.Errorf("SSHHostKeyPath = %q, want default %q", c.SSHHostKeyPath, DefaultSSHHostKeyPath)
	}
}

func TestLoadFlagOverridesEnv(t *testing.T) {
	t.Setenv(EnvSSHListenAddr, ":2222")

	c, err := Load([]string{"-ssh-addr", ":4444"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.SSHListenAddr != ":4444" {
		t.Errorf("flag should override env: SSHListenAddr = %q, want %q", c.SSHListenAddr, ":4444")
	}
}

// TestLoadHardeningDefaults: the M6 logging/caps/rate-limit fields fall back to
// their built-in defaults when neither env nor flag is set.
func TestLoadHardeningDefaults(t *testing.T) {
	for _, k := range []string{
		EnvLogLevel, EnvLogFormat, EnvMaxRooms, EnvMaxListenersPerRoom,
		EnvMaxSSHSessions, EnvSSHConnBurst, EnvSSHConnPerMinute,
		EnvRoomCreateBurst, EnvRoomCreatePerMinute,
	} {
		t.Setenv(k, "")
	}
	c, err := Load(nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"LogLevel", c.LogLevel, DefaultLogLevel},
		{"LogFormat", c.LogFormat, DefaultLogFormat},
		{"MaxRooms", c.MaxRooms, DefaultMaxRooms},
		{"MaxListenersPerRoom", c.MaxListenersPerRoom, DefaultMaxListenersPerRoom},
		{"MaxSSHSessions", c.MaxSSHSessions, DefaultMaxSSHSessions},
		{"SSHConnBurst", c.SSHConnBurst, DefaultSSHConnBurst},
		{"SSHConnPerMinute", c.SSHConnPerMinute, DefaultSSHConnPerMinute},
		{"RoomCreateBurst", c.RoomCreateBurst, DefaultRoomCreateBurst},
		{"RoomCreatePerMinute", c.RoomCreatePerMinute, DefaultRoomCreatePerMinute},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %v, want default %v", ch.name, ch.got, ch.want)
		}
	}
}

// TestLoadHardeningEnvAndFlag: env overrides defaults; a malformed int env
// safely falls back to the default (must not fail the load); a flag beats env.
func TestLoadHardeningEnvAndFlag(t *testing.T) {
	t.Setenv(EnvLogLevel, "debug")
	t.Setenv(EnvLogFormat, "json")
	t.Setenv(EnvMaxRooms, "7")
	t.Setenv(EnvMaxSSHSessions, "not-a-number") // malformed -> default
	t.Setenv(EnvRoomCreateBurst, "3")

	c, err := Load([]string{"-max-rooms", "9"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.LogLevel != "debug" || c.LogFormat != "json" {
		t.Errorf("log env not applied: level=%q format=%q", c.LogLevel, c.LogFormat)
	}
	if c.MaxRooms != 9 {
		t.Errorf("flag should override env: MaxRooms = %d, want 9", c.MaxRooms)
	}
	if c.MaxSSHSessions != DefaultMaxSSHSessions {
		t.Errorf("malformed int env must fall back to default: MaxSSHSessions = %d, want %d",
			c.MaxSSHSessions, DefaultMaxSSHSessions)
	}
	if c.RoomCreateBurst != 3 {
		t.Errorf("RoomCreateBurst env = %d, want 3", c.RoomCreateBurst)
	}
}
