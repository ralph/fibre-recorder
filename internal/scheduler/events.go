package scheduler

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/recorder"
)

// A recording's events on the stream (decision 46, concept §5). Each is in
// the past tense, with every value worked out: apply only takes them over.
// The code that decides emits them (unit.emit), and they change its copy of
// the recording with the same apply that the projection uses. So nothing
// else may change a recording.
//
// Events are forever: a kind, once written, is read by every later version.
// Fields can be added; what a field means can't change.

// topic is what the stream calls a recording.
const topic = "recording"

// event is one of a recording's events.
type event interface {
	kind() string
	// apply changes a recording as the event says. It must not fail, and do
	// the same each time: it runs again on every start.
	apply(r *Recording, at time.Time)
}

// stepper is an event that moves a recording to another state (state.go).
// emit checks that the step is possible; apply only takes it.
type stepper interface {
	event
	step() step
}

// shower is an event that clients see in a recording's history, maybe under
// another kind.
type shower interface {
	event
	show() (kind recorder.EventKind, detail map[string]any, ok bool)
}

// window is a recording's times.
type window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// booked is a new recording.
type booked struct {
	By            string        `json:"by"`
	Origin        Origin        `json:"origin"`
	Title         string        `json:"title"`
	ChannelID     string        `json:"channel_id"`
	ChannelName   string        `json:"channel_name"`
	Programme     *Programme    `json:"programme,omitempty"`
	FollowGuide   bool          `json:"follow_guide,omitempty"`
	GuideStart    time.Time     `json:"guide_start,omitzero"`
	Start         time.Time     `json:"start"`
	End           time.Time     `json:"end"`
	PaddingBefore time.Duration `json:"padding_before"`
	PaddingAfter  time.Duration `json:"padding_after"`
	Effective     window        `json:"effective"`
	NoGuide       bool          `json:"no_guide,omitempty"`    // "now", and there's nothing in the guide to tell its end
	Key           string        `json:"key,omitempty"`         // the client's idempotency key,
	Fingerprint   []byte        `json:"fingerprint,omitempty"` // and a hash of what it asked
}

func (booked) kind() string { return "booked" }
func (e booked) apply(r *Recording, at time.Time) {
	r.Origin, r.Title, r.ChannelID, r.ChannelName, r.Programme = e.Origin, e.Title, e.ChannelID, e.ChannelName, e.Programme
	r.FollowGuide, r.GuideStart, r.Start, r.End = e.FollowGuide, e.GuideStart, e.Start, e.End
	r.PaddingBefore, r.PaddingAfter, r.AskedAt = e.PaddingBefore, e.PaddingAfter, at
	r.EffectiveStart, r.EffectiveEnd = e.Effective.Start, e.Effective.End
	r.State, r.CreatedAt, r.people = StateScheduled, at, []string{e.By}
}
func (e booked) show() (recorder.EventKind, map[string]any, bool) {
	d := map[string]any{"start": e.Start, "end": e.End}
	if e.NoGuide {
		d["no_guide"] = true
	}
	return EventScheduled, d, true
}

// wanted is somebody else who booked the same (decision 34d).
type wanted struct {
	By          string `json:"by"`
	Key         string `json:"key,omitempty"`
	Fingerprint []byte `json:"fingerprint,omitempty"`
}

func (wanted) kind() string { return "wanted" }
func (e wanted) apply(r *Recording, _ time.Time) {
	if !slices.Contains(r.people, e.By) {
		r.people = append(r.people, e.By)
	}
}

// unwanted is somebody who leaves a recording to the others.
type unwanted struct {
	By string `json:"by"`
}

func (unwanted) kind() string { return "unwanted" }
func (e unwanted) apply(r *Recording, _ time.Time) {
	r.people = slices.DeleteFunc(r.people, func(p string) bool { return p == e.By })
}

// lateStart is a booking of what has begun already.
type lateStart struct {
	Seconds int `json:"seconds"`
}

func (lateStart) kind() string                { return "late_start" }
func (lateStart) apply(*Recording, time.Time) {}
func (e lateStart) show() (recorder.EventKind, map[string]any, bool) {
	return EventLateStart, map[string]any{"seconds": e.Seconds}, true
}

// changed is new times or padding, from a client. Asked moves AskedAt: the
// padding before never starts before it.
type changed struct {
	Start         time.Time     `json:"start"`
	End           time.Time     `json:"end"`
	PaddingBefore time.Duration `json:"padding_before"`
	PaddingAfter  time.Duration `json:"padding_after"`
	FollowGuide   bool          `json:"follow_guide,omitempty"`
	Asked         bool          `json:"asked,omitempty"`
}

func (changed) kind() string { return "changed" }
func (e changed) apply(r *Recording, at time.Time) {
	r.Start, r.End, r.PaddingBefore, r.PaddingAfter, r.FollowGuide = e.Start, e.End, e.PaddingBefore, e.PaddingAfter, e.FollowGuide
	if e.Asked {
		r.AskedAt = at
	}
}
func (e changed) show() (recorder.EventKind, map[string]any, bool) {
	return EventChanged, map[string]any{"start": e.Start, "end": e.End}, true
}

// renamed is a new title.
type renamed struct {
	Title string `json:"title"`
}

func (renamed) kind() string                      { return "renamed" }
func (e renamed) apply(r *Recording, _ time.Time) { r.Title = e.Title }

// movedByGuide is a recording that follows its programme to other times.
type movedByGuide struct {
	From       window    `json:"from"`
	To         window    `json:"to"`
	GuideStart time.Time `json:"guide_start"`
}

func (movedByGuide) kind() string { return "moved_by_guide" }
func (e movedByGuide) apply(r *Recording, _ time.Time) {
	r.Start, r.End, r.GuideStart, r.ambiguous = e.To.Start, e.To.End, e.GuideStart, false
}
func (e movedByGuide) show() (recorder.EventKind, map[string]any, bool) {
	return EventMovedByGuide, map[string]any{"from": e.From, "to": e.To}, true
}

// guideSeen is where the guide has the programme now, when the recording's
// times stay.
type guideSeen struct {
	GuideStart time.Time `json:"guide_start"`
}

func (guideSeen) kind() string                      { return "guide_seen" }
func (e guideSeen) apply(r *Recording, _ time.Time) { r.GuideStart = e.GuideStart }

// guideAmbiguous is a guide that has the programme twice, equally close.
type guideAmbiguous struct{}

func (guideAmbiguous) kind() string                    { return "guide_ambiguous" }
func (guideAmbiguous) apply(r *Recording, _ time.Time) { r.ambiguous = true }
func (guideAmbiguous) show() (recorder.EventKind, map[string]any, bool) {
	return EventGuideAmbiguous, nil, true
}

// planned is a new window, after padding gave way to neighbours. Rivals took
// some of it.
type planned struct {
	Effective window   `json:"effective"`
	Rivals    []string `json:"rivals,omitempty"`
}

func (planned) kind() string { return "planned" }
func (e planned) apply(r *Recording, _ time.Time) {
	r.EffectiveStart, r.EffectiveEnd = e.Effective.Start, e.Effective.End
}
func (e planned) show() (recorder.EventKind, map[string]any, bool) {
	return EventConflict, map[string]any{"recordings": e.Rivals, "start": e.Effective.Start, "end": e.Effective.End}, len(e.Rivals) > 0
}

// blocked is a recording that is due, but others are in the way.
type blocked struct {
	Recordings []string `json:"recordings"`
}

func (blocked) kind() string                { return "blocked" }
func (blocked) step() step                  { return stepBlock }
func (blocked) apply(*Recording, time.Time) {}
func (e blocked) show() (recorder.EventKind, map[string]any, bool) {
	return EventConflict, map[string]any{"recordings": e.Recordings}, true
}

type unblocked struct{}

func (unblocked) kind() string                { return "unblocked" }
func (unblocked) step() step                  { return stepUnblock }
func (unblocked) apply(*Recording, time.Time) {}

// began is a recording whose time is on. Not "started": that's the
// recorder's, once media come.
type began struct {
	Waited bool   `json:"waited,omitempty"` // others were in the way
	Dir    string `json:"dir"`
}

func (began) kind() string { return "began" }
func (began) step() step   { return stepStart }
func (e began) apply(r *Recording, at time.Time) {
	r.StartedAt, r.Waited, r.Dir = at, e.Waited, e.Dir
}

// ended is a recording whose time is over.
type ended struct{}

func (ended) kind() string                { return "ended" }
func (ended) step() step                  { return stepEnd }
func (ended) apply(*Recording, time.Time) {}

// stopped is a recording that the user ended early.
type stopped struct{}

func (stopped) kind() string                     { return "stopped" }
func (stopped) step() step                       { return stepStop }
func (stopped) apply(r *Recording, at time.Time) { r.StoppedAt = at }
func (stopped) show() (recorder.EventKind, map[string]any, bool) {
	return EventStopped, nil, true
}

// media is what a capture has, when it changes. How long it is so far, and
// how big, isn't kept: that changes all the time.
type media struct {
	Tracks        []recorder.Track `json:"tracks"`
	ApplePlayable bool             `json:"apple_playable,omitempty"`
}

func (media) kind() string { return "media" }
func (e media) apply(r *Recording, _ time.Time) {
	r.Tracks, r.ApplePlayable = e.Tracks, e.ApplePlayable
}

// captured is what a capture came to.
type captured struct {
	Outcome       recorder.Outcome  `json:"outcome"`
	Reasons       []recorder.Reason `json:"reasons,omitempty"`
	Tracks        []recorder.Track  `json:"tracks,omitempty"`
	ApplePlayable bool              `json:"apple_playable,omitempty"`
	Duration      time.Duration     `json:"duration"`
	Bytes         int64             `json:"bytes"`
}

func (captured) kind() string { return "captured" }
func (captured) step() step   { return stepCapture }
func (e captured) apply(r *Recording, _ time.Time) {
	r.Outcome, r.Reasons = e.Outcome, e.Reasons
	r.Tracks, r.ApplePlayable, r.Duration, r.Bytes = e.Tracks, e.ApplePlayable, e.Duration, e.Bytes
}

// finished is a recording that shows its outcome from now on.
type finished struct {
	Reasons []recorder.Reason `json:"reasons,omitempty"`
}

func (finished) kind() string                     { return "finished" }
func (finished) apply(r *Recording, at time.Time) { r.FinishedAt = at }
func (e finished) show() (recorder.EventKind, map[string]any, bool) {
	if len(e.Reasons) == 0 {
		return EventFinished, nil, true
	}
	return EventFinished, map[string]any{"reasons": e.Reasons}, true
}

// deferred is a recording whose files can't be made for now: "no_space" or
// "error".
type deferred struct {
	Reason string `json:"reason"`
}

func (deferred) kind() string                      { return "deferred" }
func (deferred) step() step                        { return stepDefer }
func (e deferred) apply(r *Recording, _ time.Time) { r.PendingReason = e.Reason }
func (e deferred) show() (recorder.EventKind, map[string]any, bool) {
	return EventMP4Pending, map[string]any{"reason": e.Reason}, true
}

// made is a recording whose files are there.
type made struct {
	Parts    []finalize.Part `json:"parts"`
	Duration time.Duration   `json:"duration"`
	Bytes    int64           `json:"bytes"`
}

func (made) kind() string { return "made" }
func (made) step() step   { return stepJoin }
func (e made) apply(r *Recording, _ time.Time) {
	r.Parts, r.Duration, r.Bytes, r.PendingReason = e.Parts, e.Duration, e.Bytes, ""
}

// tidied is a recording with nothing left to do.
type tidied struct{}

func (tidied) kind() string                { return "tidied" }
func (tidied) step() step                  { return stepTidy }
func (tidied) apply(*Recording, time.Time) {}

// failed is a recording with nothing to play.
type failed struct {
	Reasons []recorder.Reason `json:"reasons"`
	Error   string            `json:"error,omitempty"` // never an address
}

func (failed) kind() string { return "failed" }
func (failed) step() step   { return stepFail }
func (e failed) apply(r *Recording, at time.Time) {
	r.Outcome, r.Reasons, r.FinishedAt = recorder.Failed, e.Reasons, at
}
func (e failed) show() (recorder.EventKind, map[string]any, bool) {
	d := map[string]any{"reasons": e.Reasons}
	if e.Error != "" {
		d["error"] = e.Error
	}
	return EventFailed, d, true
}

// cancelled is a recording that the user called off before there was
// anything to play.
type cancelled struct{}

func (cancelled) kind() string { return "cancelled" }
func (cancelled) step() step   { return stepCancel }
func (cancelled) apply(r *Recording, at time.Time) {
	r.Outcome, r.FinishedAt = Cancelled, at
}
func (cancelled) show() (recorder.EventKind, map[string]any, bool) {
	return EventCancelled, nil, true
}

// deleting is a recording whose files are being deleted.
type deleting struct{}

func (deleting) kind() string                { return "deleting" }
func (deleting) step() step                  { return stepDelete }
func (deleting) apply(*Recording, time.Time) {}

// deleted is a recording whose files are gone. The projection forgets it, and
// then the stream.
type deleted struct{}

func (deleted) kind() string                { return "deleted" }
func (deleted) apply(*Recording, time.Time) {}

// noted is one of the recorder's events, as it told it: gaps, reconnections,
// and the like. Kinds that this build doesn't know are taken as these.
type noted struct {
	Kind   recorder.EventKind
	Detail map[string]any
}

func (e noted) kind() string              { return string(e.Kind) }
func (noted) apply(*Recording, time.Time) {}
func (e noted) show() (recorder.EventKind, map[string]any, bool) {
	return e.Kind, e.Detail, true
}

// reader reads one kind of event from its data.
func reader[E event]() (string, func(json.RawMessage) (event, error)) {
	var zero E
	return zero.kind(), func(data json.RawMessage) (event, error) {
		var e E
		if len(data) > 0 {
			if err := json.Unmarshal(data, &e); err != nil {
				return nil, err
			}
		}
		return e, nil
	}
}

// kinds are the readers of the events that this build knows, by kind.
var kinds = func() map[string]func(json.RawMessage) (event, error) {
	m := map[string]func(json.RawMessage) (event, error){}
	for _, r := range []func() (string, func(json.RawMessage) (event, error)){reader[booked], reader[wanted], reader[unwanted],
		reader[lateStart], reader[changed], reader[renamed], reader[movedByGuide], reader[guideSeen], reader[guideAmbiguous],
		reader[planned], reader[blocked], reader[unblocked], reader[began], reader[ended], reader[stopped], reader[media],
		reader[captured], reader[finished], reader[deferred], reader[made], reader[tidied], reader[failed], reader[cancelled],
		reader[deleting], reader[deleted]} {
		kind, read := r()
		m[kind] = read
	}
	return m
}()

// encode is an event's data on the stream.
func encode(e event) (json.RawMessage, error) {
	if n, ok := e.(noted); ok {
		if len(n.Detail) == 0 {
			return nil, nil
		}
		return json.Marshal(n.Detail)
	}
	return json.Marshal(e)
}

// decode reads an event from the stream.
func decode(kind string, data json.RawMessage) (event, error) {
	read, ok := kinds[kind]
	if !ok {
		n := noted{Kind: recorder.EventKind(kind)}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &n.Detail); err != nil {
				return nil, fmt.Errorf("%s: %w", kind, err)
			}
		}
		return n, nil
	}
	e, err := read(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	return e, nil
}

// maxEvents is how many events of its history a recording keeps. A stream
// that breaks all night would fill it with the same thing over and over.
const maxEvents = 500

// uncapped are those that are always told: how it ended.
var uncapped = []recorder.EventKind{EventStopped, EventCancelled, EventMP4Pending, EventFinished, EventFailed}

// take applies an event to a recording: its step first, if it has one. It
// returns what clients see of it, if anything.
func take(r *Recording, e event, at time.Time) (seen *Event) {
	if s, ok := e.(stepper); ok {
		r.State = steps[s.step()].to
	}
	e.apply(r, at)
	r.UpdatedAt = at
	sh, ok := e.(shower)
	if !ok {
		return nil
	}
	kind, detail, ok := sh.show()
	if !ok || r.told >= maxEvents && !slices.Contains(uncapped, kind) {
		return nil
	}
	r.told++
	seen = &Event{At: at, Kind: kind}
	if len(detail) > 0 {
		seen.Detail, _ = json.Marshal(detail) // only our own types, and what the recorder said
	}
	return seen
}
