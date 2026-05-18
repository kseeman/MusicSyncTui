package client

import (
	"errors"
	"reflect"
	"testing"
)

func TestSSHCommandArgs(t *testing.T) {
	cases := []struct {
		name    string
		cmd     SSHCommand
		want    []string
		wantErr error
	}{
		{
			name:    "host only",
			cmd:     NewSSHCommand("music.example.com", 0, "", ""),
			want:    []string{"music.example.com"},
			wantErr: nil,
		},
		{
			name: "default port 22 not emitted",
			cmd:  NewSSHCommand("h", 22, "", ""),
			want: []string{"h"},
		},
		{
			name: "custom port",
			cmd:  NewSSHCommand("h", 23234, "", ""),
			want: []string{"-p", "23234", "h"},
		},
		{
			name: "user prefix",
			cmd:  NewSSHCommand("h", 0, "alice", ""),
			want: []string{"alice@h"},
		},
		{
			name: "identity file",
			cmd:  NewSSHCommand("h", 0, "", "/keys/id_ed25519"),
			want: []string{"-i", "/keys/id_ed25519", "h"},
		},
		{
			name: "everything + destination always last",
			cmd:  NewSSHCommand("h", 2222, "bob", "/k", "-o", "StrictHostKeyChecking=accept-new"),
			want: []string{"-p", "2222", "-i", "/k", "-o", "StrictHostKeyChecking=accept-new", "bob@h"},
		},
		{
			name:    "missing host",
			cmd:     NewSSHCommand("", 22, "u", ""),
			wantErr: ErrNoHost,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.cmd.Args()
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Args() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSSHCommandArgsIsPure: Args has no side effects and is repeatable.
func TestSSHCommandArgsIsPure(t *testing.T) {
	c := NewSSHCommand("h", 99, "u", "/i", "-v")
	a1, _ := c.Args()
	a2, _ := c.Args()
	if !reflect.DeepEqual(a1, a2) {
		t.Fatalf("Args not deterministic: %v vs %v", a1, a2)
	}
	// Mutating the returned slice must not affect the builder.
	a1[0] = "MUTATED"
	a3, _ := c.Args()
	if reflect.DeepEqual(a1, a3) {
		t.Fatal("Args returned an aliased slice; mutation leaked back")
	}
}
