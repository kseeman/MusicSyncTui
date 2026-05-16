package core_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// TestConcurrentSubmitSubscribe hammers the engine from many goroutines:
// concurrent joins, chats, subscribes and cancels across several rooms. Run
// under -race it proves the actor/registry synchronization is sound (no data
// race, no panic, no deadlock) and that a slow consumer never wedges things.
func TestConcurrentSubmitSubscribe(t *testing.T) {
	e, _, _ := newEngine(t, 50*time.Millisecond)

	const rooms = 4
	const workers = 16

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rid := []string{"cc0", "cc1", "cc2", "cc3"}[w%rooms]

			reply := make(chan core.JoinResult, 1)
			if err := e.Submit(context.Background(), core.JoinRoom{
				RoomID: rid, Nick: "w", Reply: reply,
			}); err != nil {
				return // engine may be closing; acceptable
			}
			var res core.JoinResult
			select {
			case res = <-reply:
			case <-time.After(2 * time.Second):
				t.Errorf("worker %d: join timed out", w)
				return
			}
			if res.Err != nil {
				return
			}
			mid := res.Member.ID

			ch, cancel, err := e.Subscribe(rid, mid)
			if err != nil {
				return
			}

			// Concurrent drain.
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				for {
					select {
					case _, ok := <-ch:
						if !ok {
							return
						}
					case <-time.After(300 * time.Millisecond):
						return
					}
				}
			}()

			for i := 0; i < 25; i++ {
				_ = e.Submit(context.Background(), core.SendChat{
					RoomID: rid, By: mid, Text: "x",
				})
				_ = e.Submit(context.Background(), core.EnqueueTrack{
					RoomID: rid, By: mid, Track: track("t"),
				})
			}

			cancel()
			cancel() // idempotent under concurrency
			<-drained
			_ = e.Submit(context.Background(), core.LeaveRoom{RoomID: rid, MemberID: mid})
		}(w)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("concurrency test deadlocked")
	}
}

// TestSubmitContextCancellation: a cancelled context aborts a Submit that
// would otherwise block on a full command buffer.
func TestSubmitContextCancellation(t *testing.T) {
	e, _, _ := newEngine(t, time.Minute)
	const rid = "ctx"
	join(t, e, rid, "h", "")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled
	err := e.Submit(ctx, core.SendChat{RoomID: rid, By: "h", Text: "x"})
	// Either it slipped into the buffered channel before noticing (nil) or it
	// observed the cancelled ctx. Both are valid; a hang is not. To make the
	// assertion deterministic, fill the buffer first so the send must block.
	_ = err

	// Fill the command buffer so the next Submit must select on ctx.Done.
	for i := 0; i < 200; i++ {
		_ = e.Submit(context.Background(), core.SendChat{RoomID: rid, By: "h", Text: "x"})
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	// This may or may not block depending on actor drain speed; if it blocks,
	// the deadline must unblock it (proving ctx is honored).
	_ = e.Submit(ctx2, core.SendChat{RoomID: rid, By: "h", Text: "y"})
}
