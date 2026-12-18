package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"fibre-recorder/internal/recorder"
)

// State is where a recording is in its life (spec §5). Only advance changes
// it, and steps says how.
type State string

const (
	StateScheduled State = "scheduled" // booked
	StateWaiting   State = "waiting"   // it's time, but others are in the way
	StateRecording State = "recording" // its time is on
	StateEnding    State = "ending"    // its time is over, or it was stopped; capture writes what it still has
	StateJoining   State = "joining"   // its files are being made
	StatePending   State = "pending"   // it has its outcome, but the files can't be made yet
	StateTidying   State = "tidying"   // it has its files; the thumbnail, or somebody who watches, is missing
	StateDone      State = "done"      // there's nothing left to do
	StateDeleting  State = "deleting"  // its files are being deleted, then it's gone
)

// step is something that moves a recording to another state.
type step string

const (
	stepBlock   step = "block"   // it's time to start, but there's no room
	stepUnblock step = "unblock" // the guide, or the user, has moved it to later
	stepStart   step = "start"
	stepEnd     step = "end"     // its time is over
	stepStop    step = "stop"    // by the user
	stepCapture step = "capture" // capture has ended, and there are media
	stepDefer   step = "defer"   // the files can't be made for now
	stepJoin    step = "join"    // the files are there
	stepTidy    step = "tidy"    // everything else is done, too
	stepFail    step = "fail"    // there's nothing to play: its time passed, nothing came, or it's lost
	stepCancel  step = "cancel"  // by the user, before there was anything to play
	stepDelete  step = "delete"  // by the user
)

// steps is the life of a recording: what can happen in which state, and
// where it leads. The table in the spec is compared with it in a test.
var steps = map[step]struct {
	from []State
	to   State
}{
	stepBlock:   {[]State{StateScheduled}, StateWaiting},
	stepUnblock: {[]State{StateWaiting}, StateScheduled},
	stepStart:   {[]State{StateScheduled, StateWaiting}, StateRecording},
	stepEnd:     {[]State{StateRecording}, StateEnding},
	stepStop:    {[]State{StateRecording}, StateEnding},
	// After a restart, what was captured is looked at again.
	stepCapture: {[]State{StateRecording, StateEnding, StateJoining}, StateJoining},
	stepDefer:   {[]State{StateJoining, StatePending}, StatePending},
	stepJoin:    {[]State{StateJoining, StatePending}, StateTidying},
	stepTidy:    {[]State{StateTidying}, StateDone},
	stepFail:    {[]State{StateScheduled, StateWaiting, StateRecording, StateEnding, StateJoining, StatePending}, StateDone},
	stepCancel:  {[]State{StateScheduled, StateWaiting, StateEnding}, StateDone},
	stepDelete:  {[]State{StateScheduled, StateWaiting, StateEnding, StateJoining, StatePending, StateTidying, StateDone}, StateDeleting},
}

// can reports whether a step is possible now.
func (r *Recording) can(s step) bool { return slices.Contains(steps[s].from, r.State) }

// advance takes a step, or returns an ErrState.
func (r *Recording) advance(s step) error {
	if !r.can(s) {
		return fmt.Errorf("%w: %s while %s", ErrState, s, r.State)
	}
	r.State = steps[s].to
	return nil
}

// conclude takes a step after which a recording shows its outcome.
func (r *Recording) conclude(s step, o recorder.Outcome, now time.Time) error {
	if err := r.advance(s); err != nil {
		return err
	}
	r.Outcome, r.FinishedAt = o, now
	return nil
}

// lapse ends a recording whose time is over. That's done whenever one is read,
// so that StateRecording always means that its time is on.
func (r *Recording) lapse(now time.Time) {
	if r.State == StateRecording && !now.Before(r.EffectiveEnd) {
		r.advance(stepEnd)
	}
}

// planned reports whether a recording hasn't started yet.
func (r *Recording) planned() bool { return r.State == StateScheduled || r.State == StateWaiting }

// claims reports whether a recording has a claim to its time. The library
// asks the same before it deletes a playlist.
func (r *Recording) claims() bool { return r.planned() || r.State == StateRecording }

// Cancelled is the outcome of a recording that was called off.
const Cancelled recorder.Outcome = "cancelled"

// Status is what clients see of the state and the outcome.
type Status string

const (
	StatusScheduled  Status = "scheduled"
	StatusRecording  Status = "recording"
	StatusFinalizing Status = "finalizing"
	StatusCompleted  Status = "completed"
	StatusPartial    Status = "partial"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
	StatusDeleting   Status = "deleting"
)

// Statuses are all there are.
var Statuses = []Status{StatusScheduled, StatusRecording, StatusFinalizing, StatusCompleted, StatusPartial, StatusFailed, StatusCancelled, StatusDeleting}

// statusOf are the states with a status of their own. In the others, it's
// the outcome.
var statusOf = map[State]Status{
	StateScheduled: StatusScheduled,
	StateWaiting:   StatusScheduled,
	StateRecording: StatusRecording,
	StateEnding:    StatusFinalizing,
	StateJoining:   StatusFinalizing,
	StateDeleting:  StatusDeleting,
}

// Status is how far the recording is, and then what became of it.
func (r *Recording) Status() Status {
	if s, ok := statusOf[r.State]; ok {
		return s
	}
	return Status(r.Outcome)
}

// statusSQL is lapse and Status in SQL. The parameter is the time.
var statusSQL = func() string {
	expr := fmt.Sprintf(`CASE CASE WHEN r.state = '%s' AND r.effective_end <= ? THEN '%s' ELSE r.state END`, StateRecording, steps[stepEnd].to)
	for _, state := range slices.Sorted(maps.Keys(statusOf)) {
		expr += fmt.Sprintf(` WHEN '%s' THEN '%s'`, state, statusOf[state])
	}
	return expr + ` ELSE r.outcome END`
}()

// Waiting is the phase of a recording that others are in the way of. While
// it's recording, the phase is the recorder's.
const Waiting recorder.Phase = "waiting"

// Action is something a client can do with a recording.
type Action string

const (
	ActionEdit   Action = "edit"   // Update, anything
	ActionExtend Action = "extend" // Update, to a later end
	ActionCancel Action = "cancel"
	ActionDelete Action = "delete"
	ActionPlay   Action = "play"
)

// allows reports whether an action is possible now.
func (r *Recording) allows(a Action) bool {
	switch a {
	case ActionEdit:
		return r.planned() && !r.shared
	case ActionExtend:
		return r.State == StateRecording
	case ActionCancel:
		return r.claims() && !r.shared
	case ActionDelete:
		return r.can(stepDelete) || r.shared && r.State != StateDeleting
	case ActionPlay:
		return r.PlaybackAvailable()
	}
	return false
}

// Actions are those that are possible now.
func (r *Recording) Actions() []Action {
	all := []Action{ActionEdit, ActionExtend, ActionCancel, ActionDelete, ActionPlay}
	return slices.DeleteFunc(all, func(a Action) bool { return !r.allows(a) })
}

// PlaybackAvailable reports whether there is something to play.
func (r *Recording) PlaybackAvailable() bool {
	return len(r.Tracks) > 0 && r.Outcome != recorder.Failed && r.Outcome != Cancelled && r.State != StateDeleting
}

// FileState is how far the recording's video files are.
type FileState string

const (
	FilesMaking  FileState = "making"
	FilesWaiting FileState = "waiting" // for PendingReason to pass
	FilesReady   FileState = "ready"
)

// Files returns how far the video files are, or "" if there are none to
// expect, or not yet.
func (r *Recording) Files() FileState {
	switch {
	case r.State == StateJoining:
		return FilesMaking
	case r.State == StatePending:
		return FilesWaiting
	case len(r.Parts) > 0 && r.State != StateDeleting:
		return FilesReady
	}
	return ""
}
