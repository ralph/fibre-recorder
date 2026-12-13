package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fibre-recorder/internal/store"
)

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, nil, &out, &errb)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(t, "version")
	if code != 0 || !strings.HasPrefix(out, "fibre-recorder dev") {
		t.Errorf("got %d %q", code, out)
	}
}

func TestUnknownCommand(t *testing.T) {
	if code, _, errOut := runCmd(t, "frobnicate"); code != 2 || !strings.Contains(errOut, "Usage") {
		t.Errorf("got %d %q", code, errOut)
	}
	if code, _, _ := runCmd(t); code != 2 {
		t.Errorf("no args: got %d", code)
	}
}

func TestBackupCommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "fibre-recorder.toml")
	args := []string{"backup", "--config", cfg, "--set", "paths.data=" + dir, "--set", "paths.recordings=" + filepath.Join(dir, "rec")}
	if code, _, _ := runCmd(t, args...); code == 0 {
		t.Fatal("backup without a database should fail")
	}
	if _, err := os.Stat(filepath.Join(dir, "fibre-recorder.db")); err == nil {
		t.Fatal("backup created a database")
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "fibre-recorder.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	code, out, errOut := runCmd(t, args...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	path := strings.TrimSpace(out)
	if filepath.Dir(path) != filepath.Join(dir, "backups") {
		t.Errorf("snapshot at %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}
