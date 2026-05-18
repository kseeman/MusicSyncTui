package core_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestRoomPasswordAndNickname table-drives the optional-password join path:
// the room password is set by the FIRST joiner; subsequent joins must supply
// the matching password. A wrong password yields JoinResult.Err and creates
// no membership; the nickname is carried through on success.
func TestRoomPasswordAndNickname(t *testing.T) {
	tests := []struct {
		name        string
		roomPW      string // password the room is created with (first join)
		joinPW      string // password the second join supplies
		wantJoinErr bool
	}{
		{"no password, none supplied", "", "", false},
		{"password set, correct supplied", "hunter2", "hunter2", false},
		{"password set, wrong supplied", "hunter2", "nope", true},
		{"password set, empty supplied", "hunter2", "", true},
		{"no password, irrelevant supplied", "", "whatever", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, _, _ := newEngine(t, time.Minute)
			const rid = "pw"

			// First joiner establishes the room (and its password).
			first := join(t, e, rid, "owner", tc.roomPW)
			if first.Err != nil {
				t.Fatalf("first join failed: %v", first.Err)
			}

			// Second joiner with tc.joinPW.
			reply := make(chan core.JoinResult, 1)
			if err := e.Submit(context.TODO(), core.JoinRoom{
				RoomID: rid, Nick: "second", Password: tc.joinPW, Reply: reply,
			}); err != nil {
				t.Fatalf("Submit(JoinRoom): %v", err)
			}
			var res core.JoinResult
			select {
			case res = <-reply:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for JoinResult")
			}

			if tc.wantJoinErr {
				if !errors.Is(res.Err, core.ErrWrongPassword) {
					t.Fatalf("Err = %v, want ErrWrongPassword", res.Err)
				}
				if res.Member.ID != "" {
					t.Fatalf("rejected join must not yield a member: %+v", res.Member)
				}
				// Membership unchanged: subscribe and confirm only the owner.
				ch, cancel, _ := e.Subscribe(rid, first.Member.ID)
				defer cancel()
				st := latestState(t, ch)
				if len(st.Members) != 1 {
					t.Fatalf("members after rejected join = %d, want 1", len(st.Members))
				}
				return
			}

			if res.Err != nil {
				t.Fatalf("join should succeed, got %v", res.Err)
			}
			if res.Member.Nick != "second" {
				t.Fatalf("nick = %q, want second", res.Member.Nick)
			}
			if res.Member.ID == first.Member.ID {
				t.Fatal("second member must have a distinct ID")
			}
			if res.HostID != first.Member.ID {
				t.Fatalf("HostID = %q, want first %q", res.HostID, first.Member.ID)
			}
		})
	}
}
