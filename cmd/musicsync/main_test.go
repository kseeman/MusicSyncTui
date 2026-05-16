package main

import "testing"

func TestBareHost(t *testing.T) {
	cases := []struct{ in, want string }{
		{"music.example.com", "music.example.com"},
		{"user@music.example.com", "music.example.com"},
		{"music.example.com:2222", "music.example.com"},
		{"alice@host:2222", "host"},
		{"host", "host"},
	}
	for _, tc := range cases {
		if got := bareHost(tc.in); got != tc.want {
			t.Errorf("bareHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveAudioBase(t *testing.T) {
	cases := []struct {
		name                 string
		explicit, host, room string
		noAudio              bool
		want                 string
	}{
		{"no room => disabled", "", "h", "", false, ""},
		{"no-audio overrides everything", "http://x", "h", "r", true, ""},
		{"explicit url wins", "http://music:9000", "h", "r", false, "http://music:9000"},
		{"defaults from host on 8000", "", "music.example.com", "r", false, "http://music.example.com:8000"},
		{"defaults strip user@host:port", "", "u@host:2222", "r", false, "http://host:8000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveAudioBase(tc.explicit, tc.host, tc.room, tc.noAudio); got != tc.want {
				t.Fatalf("resolveAudioBase = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRunArgValidation: the CLI requires exactly one <host> arg.
func TestRunArgValidation(t *testing.T) {
	if err := run([]string{}); err == nil {
		t.Fatal("no host: expected error")
	}
	if err := run([]string{"a", "b"}); err == nil {
		t.Fatal("two hosts: expected error")
	}
	if err := run([]string{"-bogusflag"}); err == nil {
		t.Fatal("bad flag: expected error")
	}
}
