package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSwapIsAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}
	p := func(name string) string { return filepath.Join(dir, name) }
	write("db", "old db")
	write("db-wal", "old wal")
	write("db.restoring", "new db")
	write("events", "old events")

	// The new event log isn't there: nothing changes.
	err := swap([]move{{"", p("db-wal")}, {p("db.restoring"), p("db")}, {p("events.restoring"), p("events")}})
	if err == nil {
		t.Fatal("swap without the new event log")
	}
	for name, want := range map[string]string{"db": "old db", "db-wal": "old wal", "db.restoring": "new db", "events": "old events"} {
		if got := read(name); got != want {
			t.Errorf("after a failed swap, %s has %q, want %q", name, got, want)
		}
	}

	write("events.restoring", "new events")
	if err := swap([]move{{"", p("db-wal")}, {p("db.restoring"), p("db")}, {p("events.restoring"), p("events")}}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 || read("db") != "new db" || read("events") != "new events" {
		t.Errorf("after the swap: %v, db %q, events %q", entries, read("db"), read("events"))
	}
}
