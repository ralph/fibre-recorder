package events

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"
)

func TestSnapshotAndRestore(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	var last uint64
	for i := range 300 { // more than one chunk
		r := fmt.Sprintf("r%03d", i)
		seq, err := l.Append(ctx, last, commit("c"+r, ev("recording", r, "booked"), ev("recording", r, "blocked")))
		if err != nil {
			t.Fatal(err)
		}
		last = seq
	}
	// A deleted recording leaves a gap, and the sequences go on after it.
	if err := l.Forget(ctx, "recording", "r299"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := l.Snapshot(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if names := tarNames(t, buf.Bytes()); !slices.Equal(names, []string{"RECORDER.json", "RECORDER.arc.s2"}) {
		t.Fatalf("snapshot has %v", names)
	}
	// Writing goes on while the snapshot is restored elsewhere.
	if _, err := l.Append(ctx, last, commit("later", ev("recording", "r300", "booked"))); err != nil {
		t.Fatal(err)
	}

	r := open(t, t.TempDir())
	if err := r.Restore(ctx, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	var p projection
	f, err := r.Follow(ctx, p.apply)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.seqs(); len(got) != 299 || got[0] != 1 || got[298] != 299 {
		t.Fatalf("restored %d commits, %v … %v", len(got), got[:1], got[len(got)-1:])
	}
	if f.Position() != 300 {
		t.Errorf("position %d, want 300: the purged last commit still counts", f.Position())
	}
	// The restored log takes events after the last sequence it had.
	if seq, err := r.Append(ctx, 300, commit("next", ev("recording", "r301", "booked"))); err != nil || seq != 301 {
		t.Fatalf("append after restore: %d, %v", seq, err)
	}
}

func TestRestoreNeedsANewLog(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	var buf bytes.Buffer
	if err := l.Snapshot(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	if err := l.Restore(ctx, bytes.NewReader(buf.Bytes())); err == nil {
		t.Fatal("restored over events")
	}
	if lastSeq(t, l) != 1 {
		t.Error("the events are gone")
	}
}

func TestRestoreRefusesWhatIsntASnapshot(t *testing.T) {
	ctx := t.Context()
	for name, data := range map[string][]byte{
		"not tar":   []byte("SQLite format 3\x00"),
		"empty tar": tarOf(t, nil),
		"no data":   tarOf(t, map[string]string{"RECORDER.json": `{}`}),
	} {
		l := open(t, t.TempDir())
		if err := l.Restore(ctx, bytes.NewReader(data)); err == nil {
			t.Errorf("%s: restored", name)
		}
		// Whatever went wrong, the log still takes events.
		if _, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked"))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func tarNames(t *testing.T, data []byte) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	return buf.Bytes()
}

// More than the server sends before it waits for an answer (8 MiB), in
// chunks that don't compress: the flow control is used.
func TestSnapshotOfMoreThanAWindow(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	noise := make([]byte, 3<<10)
	var last uint64
	for i := range 3500 {
		rand.Read(noise)
		data, _ := json.Marshal(map[string]string{"noise": base64.StdEncoding.EncodeToString(noise)})
		r := fmt.Sprintf("r%04d", i)
		seq, err := l.Append(ctx, last, commit("c"+r, Event{Topic: "recording", ID: r, Kind: "booked", Data: data}))
		if err != nil {
			t.Fatal(err)
		}
		last = seq
	}
	var buf bytes.Buffer
	if err := l.Snapshot(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if n := tarSize(t, buf.Bytes(), "RECORDER.arc.s2"); n < 9<<20 {
		t.Fatalf("the stream's archive has %d bytes: too few to need flow control", n)
	}
	r := open(t, t.TempDir())
	if err := r.Restore(ctx, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	if got := lastSeq(t, r); got != last {
		t.Fatalf("restored up to %d, want %d", got, last)
	}
}

func tarSize(t *testing.T, data []byte, name string) int64 {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h.Name == name {
			return h.Size
		}
	}
}
