package scheduler

import (
	"strings"
	"testing"
	"time"
)

// Busy says what would suffer from a restart now, from the database alone.
func TestBusy(t *testing.T) {
	onBench(t, func(b *bench) {
		b.finalizer(func(f *fakeFinalizer) { f.takes = time.Minute })
		b.guide("one 20:15 21:45 Film")
		b.book("One 20:15 Film") // 20:13 with padding
		busy := func() string {
			b.Helper()
			got, err := Busy(b.Context(), b.st.DB(), time.Now().UTC())
			if err != nil {
				b.Fatal(err)
			}
			return strings.Join(got, "; ")
		}
		b.skipTo("19:57")
		if got := busy(); got != "" {
			b.Errorf("at 19:57: %q", got)
		}
		b.goTo("19:58:30")
		if got := busy(); got != `"Film" (One) starts at 20:13` {
			b.Errorf("at 19:58:30: %q", got)
		}
		b.goTo("20:30")
		if got := busy(); got != `"Film" (One) records until 21:55` {
			b.Errorf("at 20:30: %q", got)
		}
		b.goTo("21:55:30")
		if got := busy(); got != `"Film" (One) is being finished` {
			b.Errorf("at 21:55:30: %q", got)
		}
		b.goTo("21:58")
		if got := busy(); got != "" {
			b.Errorf("when it's done: %q", got)
		}
	})
}
