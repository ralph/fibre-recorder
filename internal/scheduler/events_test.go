package scheduler

import (
	"testing"
	"time"

	"fibre-recorder/internal/recorder"
)

// What the recorder saw keeps its time and detail on the stream.
func TestNotedRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 17, 20, 15, 3, 0, time.UTC)
	in := noted{At: at, Kind: "gap", Detail: map[string]any{"seconds": 4.0}}
	data, err := encode(in)
	if err != nil {
		t.Fatal(err)
	}
	e, err := decode(in.kind(), data)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := e.(noted)
	if !ok || !out.At.Equal(at) || out.Kind != "gap" || out.Detail["seconds"] != 4.0 {
		t.Fatalf("%s: %+v", data, e)
	}
	r := &Recording{State: StateRecording}
	if seen := take(r, out, at.Add(time.Minute)); seen == nil || !seen.At.Equal(at) || seen.Kind != recorder.EventKind("gap") {
		t.Errorf("%+v", seen)
	}
}
