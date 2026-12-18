package scheduler

import (
	"testing"
	"time"
)

// Busy says what would suffer from a restart now, from the database alone.
func TestBusy(t *testing.T) {
	onBench(t, func(b *bench) {
		b.finalizer(func(f *fakeFinalizer) { f.takes = time.Minute })
		b.guide("one 20:15 21:45 Film")
		r := b.book("One 20:15 Film") // 20:13 with padding
		busy := func(want Status) {
			b.Helper()
			got, err := Busy(b.Context(), b.st.DB(), time.Now())
			if err != nil {
				b.Fatal(err)
			}
			if want == "" {
				if len(got) != 0 {
					b.Errorf("at %s: %v", time.Now().Format("15:04:05"), got)
				}
				return
			}
			if len(got) != 1 || got[0].ID != r.ID || got[0].Status() != want {
				b.Errorf("at %s: %v, want %s", time.Now().Format("15:04:05"), got, want)
			}
		}
		b.skipTo("19:57")
		busy("")
		b.goTo("19:58:30")
		busy(StatusScheduled)
		b.goTo("20:30")
		busy(StatusRecording)
		b.goTo("21:55:30")
		busy(StatusFinalizing)
		b.goTo("21:58")
		busy("")
	})
}
