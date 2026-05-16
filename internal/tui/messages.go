package tui

import (
	"time"

	"github.com/kseeman/MusicSyncTui/internal/core"
)

// coreEventMsg wraps a core.Event delivered into the Bubble Tea program by the
// sshtui bridge goroutine via program.Send. The model type-switches on Event.
type coreEventMsg struct{ Event core.Event }

// coreClosedMsg is delivered (by the bridge) when the subscription channel is
// closed (room GC or cancel). It tells the model the live feed has ended.
type coreClosedMsg struct{}

// CoreEventMsg wraps ev as the message a transport bridge feeds into a running
// program via (*tea.Program).Send. It is the exported constructor for the
// internal coreEventMsg so the sshtui bridge (a different package) can deliver
// core events the model already knows how to fold in. Unit tests use the
// in-process drain instead and never need this.
func CoreEventMsg(ev core.Event) any { return coreEventMsg{Event: ev} }

// CoreClosedMsg is the message a transport bridge sends when the subscription
// feed closes (room GC / cancel). Exported counterpart of coreClosedMsg.
func CoreClosedMsg() any { return coreClosedMsg{} }

// joinResultMsg carries the outcome of an asynchronous JoinRoom submission.
// On success the model transitions Join -> Room and subscribes; on failure it
// stays on the Join screen and shows the error.
type joinResultMsg struct {
	Result core.JoinResult
	// SubmitErr is a transport-level Submit error (e.g. engine closed),
	// distinct from Result.Err (a domain error like wrong password).
	SubmitErr error
}

// subscribedMsg carries the event channel + cancel returned by Subscribe,
// produced by the join command once membership is granted. The model stores
// cancel and starts draining via subscriptionCmd.
type subscribedMsg struct {
	Events <-chan core.Event
	Cancel func()
	Err    error
}

// tickMsg drives the ~250ms progress/animation tick. It carries no data: the
// model recomputes the displayed position from the latest PlaybackClock using
// the real monotonic clock, so no per-tick network round-trip occurs.
type tickMsg time.Time

// toastExpireMsg clears the transient status toast if it has not been
// superseded. The seq guards against an older timer clearing a newer toast.
type toastExpireMsg struct{ seq uint64 }

// searchResultMsg carries the outcome of an asynchronous library search.
type searchResultMsg struct {
	Query   string
	Results []SearchResult
	Err     error
}
