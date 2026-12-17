package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestOpenCreatesDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data", "fibre-recorder.db")
	s, err := Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	id, err := s.ServerID(t.Context())
	if err != nil || len(id) != 36 {
		t.Fatalf("server id %q, %v", id, err)
	}
	s.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("database mode = %v, want 0600", fi.Mode().Perm())
	}

	s, err = Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, _ := s.ServerID(t.Context()); again != id {
		t.Errorf("server id changed on reopen: %q → %q", id, again)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "backups")); len(entries) != 0 {
		t.Errorf("no migration pending, but %d snapshot(s) written", len(entries))
	}
}

func TestOpenRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open(t.Context(), filepath.Join(".dev", "config", "fibre-recorder.db"), filepath.Join(".dev", "config", "backups"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(".dev", "config", "fibre-recorder.db")); err != nil {
		t.Error(err)
	}
}

func TestMigrationSnapshotAndRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	backups := filepath.Join(dir, "backups")
	v1 := fstest.MapFS{"001_init.sql": {Data: []byte(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)}}
	s, err := open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	broken := fstest.MapFS{
		"001_init.sql":  v1["001_init.sql"],
		"002_good.sql":  {Data: []byte(`CREATE TABLE a (x INTEGER);`)},
		"003_wrong.sql": {Data: []byte(`CREATE TABLE b (x INTEGER); NOT SQL;`)},
	}
	_, err = open(ctx, path, backups, broken)
	if err == nil || !strings.Contains(err.Error(), "003_wrong") {
		t.Fatalf("want error naming 003_wrong, got %v", err)
	}
	entries, _ := os.ReadDir(backups)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "pre-migration-002-") {
		t.Fatalf("want one pre-migration-002 snapshot, got %v", entries)
	}

	s, err = open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var versions []int
	rows, _ := s.DB().Query(`SELECT version FROM schema_migrations ORDER BY version`)
	for rows.Next() {
		var v int
		rows.Scan(&v)
		versions = append(versions, v)
	}
	rows.Close()
	if len(versions) != 1 || versions[0] != 1 {
		t.Errorf("applied versions = %v, want [1]: a failed upgrade applies nothing", versions)
	}
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('a', 'b')`).Scan(&n)
	if n != 0 {
		t.Error("tables from the failed upgrade exist")
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	v1 := fstest.MapFS{"001_init.sql": {Data: []byte(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)}}
	v2 := fstest.MapFS{"001_init.sql": v1["001_init.sql"], "002_more.sql": {Data: []byte(`CREATE TABLE a (x INTEGER);`)}}
	s, err := open(ctx, path, dir, v2)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, err = open(ctx, path, dir, v1)
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("an older binary opening a newer database: want an error saying so, got %v", err)
	}
}

func TestOpenExisting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	if _, err := OpenExisting(ctx, path); err == nil {
		t.Fatal("OpenExisting of a missing database: want an error")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("OpenExisting created a database")
	}
	// An empty database: OpenExisting must not add the migration bookkeeping.
	s, err := connect(ctx, path, serverParams)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenExisting(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Snapshot(ctx, filepath.Join(dir, "copy.db")); err != nil {
		t.Fatal(err)
	}
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n)
	if n != 0 {
		t.Errorf("OpenExisting changed the schema: %d objects, want 0", n)
	}
	if _, err := s.DB().Exec(`CREATE TABLE x (y INTEGER)`); err == nil {
		t.Error("OpenExisting allowed a write: want a read-only connection")
	}
}

func TestOpenRefusesForeignDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	s, err := connect(ctx, path, serverParams)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`CREATE TABLE meta (k TEXT)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, path, filepath.Join(dir, "backups")); err == nil || !strings.Contains(err.Error(), "no fibre-recorder migration history") {
		t.Fatalf("got %v, want a refusal", err)
	}
	s, err = OpenExisting(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'schema_migrations'`).Scan(&n)
	if n != 0 {
		t.Error("the refused database was changed")
	}
}

func TestBadMigrationName(t *testing.T) {
	_, err := open(context.Background(), filepath.Join(t.TempDir(), "x.db"), t.TempDir(),
		fstest.MapFS{"init.sql": {Data: []byte(`SELECT 1;`)}})
	if err == nil || !strings.Contains(err.Error(), "NNN_name.sql") {
		t.Fatalf("got %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dest := filepath.Join(dir, "backups", "copy.db")
	if err := s.Snapshot(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(t.Context(), dest); !errors.Is(err, fs.ErrExist) {
		t.Errorf("second snapshot to the same name: got %v, want fs.ErrExist", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "backups", ".*.tmp")); len(left) > 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
	copyStore, err := Open(t.Context(), dest, filepath.Join(dir, "other"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	a, _ := s.ServerID(t.Context())
	b, _ := copyStore.ServerID(t.Context())
	if a != b {
		t.Errorf("snapshot server id %q, want %q", b, a)
	}
}

func TestOpenCurrent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	v1 := fstest.MapFS{"001_init.sql": {Data: []byte(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)}}
	v2 := fstest.MapFS{"001_init.sql": v1["001_init.sql"], "002_more.sql": {Data: []byte(`CREATE TABLE a (x INTEGER);`)}}
	if _, err := openCurrent(ctx, path, v1); err == nil {
		t.Fatal("no database: want an error")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("OpenCurrent created a database")
	}
	s, err := open(ctx, path, dir, v1)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := openCurrent(ctx, path, v2); err == nil || !strings.Contains(err.Error(), "lacks migration 002_more") {
		t.Fatalf("older schema: got %v, want a refusal", err)
	}
	s, err = openCurrent(ctx, path, v1)
	if err != nil {
		t.Fatalf("matching schema: %v", err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(`INSERT INTO meta (key, value) VALUES ('k', 'v')`); err != nil {
		t.Errorf("OpenCurrent must allow writes: %v", err)
	}
}

func TestTimeSortsAsText(t *testing.T) {
	a := time.Date(2026, 12, 13, 9, 5, 0, 0, time.FixedZone("CET", 3600))
	b := a.Add(1500 * time.Millisecond)
	if !(Time(a) < Time(b)) || Time(a) != "2026-12-13T08:05:00.000Z" {
		t.Fatalf("Time: %q, %q", Time(a), Time(b))
	}
	got, err := ParseTime(Time(b))
	if err != nil || !got.Equal(b) {
		t.Fatalf("ParseTime: %v, %v", got, err)
	}
}

func TestIsUnique(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(context.Background(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db := st.DB()
	db.Exec(`CREATE TABLE u (k TEXT UNIQUE, n INTEGER NOT NULL)`)
	db.Exec(`INSERT INTO u VALUES ('a', 1)`)
	_, dup := db.Exec(`INSERT INTO u VALUES ('a', 2)`)
	_, null := db.Exec(`INSERT INTO u VALUES ('b', NULL)`)
	if !IsUnique(dup) || IsUnique(null) || IsUnique(nil) {
		t.Errorf("dup %v, null %v", dup, null)
	}
}

// migrationsTo are the migrations as they were at a version.
func migrationsTo(t *testing.T, version int) fs.FS {
	out := fstest.MapFS{}
	names, _ := fs.Glob(migrationsFS(), "*.sql")
	for _, name := range names[:version] {
		b, err := fs.ReadFile(migrationsFS(), name)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = &fstest.MapFile{Data: b}
	}
	return out
}

// A recording is the same after the states were put into one column.
func TestRecordingStates(t *testing.T) {
	dir := t.TempDir()
	path, backups := filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups")
	s, err := open(t.Context(), path, backups, migrationsTo(t, 4))
	if err != nil {
		t.Fatal(err)
	}
	cases := [][]string{ // the state it should get, with a # if there are two, and what it has
		{"scheduled", "scheduled", "0", "", "[]", "1"},
		{"waiting", "scheduled", "1", "", "[]", "1"},
		{"recording", "recording", "1", "", "[]", "1"},
		{"ending", "recording", "0", "2026-12-13T20:00:00.000Z", "[]", "1"},
		{"recording#stopped when it was over", "recording", "0", "2026-12-13T21:00:01.000Z", "[]", "1"},
		{"joining", "finalizing", "0", "2026-12-13T20:00:00.000Z", "[]", "1"},
		{"pending partial", "partial", "0", "", "[]", "1"},
		{"tidying completed", "completed", "0", "", "[{}]", "1"},
		{"done completed", "completed", "0", "", "[{}]", "0"},
		{"done failed", "failed", "0", "", "[]", "0"},
		{"done cancelled", "cancelled", "0", "", "[]", "0"},
	}
	for _, c := range cases {
		if _, err := s.DB().Exec(`INSERT INTO recordings (id, status, waiting, stopped_at, parts, open, origin, title, channel_name, follow_guide, start_at, end_at,
			padding_before, padding_after, asked_at, effective_start, effective_end, created_at, updated_at)
			VALUES (?, ?, ?, nullif(?, ''), ?, ?, 'now', '', '', 0, '', '', 0, 0, '', '', '2026-12-13T21:00:00.000Z', '', '')`, c[0], c[1], c[2], c[3], c[4], c[5]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB().Exec(`INSERT INTO recording_events (recording_id, at, kind, detail) VALUES ('pending partial', '', 'mp4_pending', '{"reason":"no_space"}')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = open(t.Context(), path, backups, migrationsTo(t, 5)); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var reasons string
	if err := s.DB().QueryRow(`SELECT group_concat(id || pending_reason) FROM recordings WHERE pending_reason <> '' OR stopped_at >= effective_end`).Scan(&reasons); err != nil || reasons != "pending partialno_space" {
		t.Errorf("%q, %v", reasons, err)
	}
	rows, err := s.DB().Query(`SELECT id, rtrim(state || ' ' || outcome) FROM recordings`)
	states, err := Collect(rows, err, func(row Scanner) (c [2]string, err error) { err = row.Scan(&c[0], &c[1]); return c, err })
	if err != nil || len(states) != len(cases) {
		t.Errorf("%v, %v", states, err)
	}
	for _, c := range states {
		if want, _, _ := strings.Cut(c[0], "#"); want != c[1] {
			t.Errorf("%q, want %q", c[1], c[0])
		}
	}
}

// What is there from before people belongs to the admin, and every device to
// a person of its own.
func TestPeopleMigration(t *testing.T) {
	dir := t.TempDir()
	path, backups := filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups")
	s, err := open(t.Context(), path, backups, migrationsTo(t, 5))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`
		INSERT INTO devices (id, name, token_hash, created_at, revoked_at) VALUES ('d1', 'Tuner', x'01', 'then', NULL), ('d2', 'tuner', x'02', '', ''), ('d3', 'Admin', x'05', '', NULL);
		INSERT INTO pairing_codes (code_hash, created_at, expires_at) VALUES (x'03', '', '');
		INSERT INTO playlists (id, name, client_ref, url, guide_url, connection_limit, created_at, updated_at, playlist_next_at, guide_next_at)
			VALUES ('p1', 'List', 'ref', 'http://iptv.example.invalid/', 'http://iptv.example.invalid/guide', 2, '', '', '', ''), ('p2', 'Other', NULL, 'http://two.example.invalid/', NULL, NULL, '', '', '', '');
		INSERT INTO channels (id, playlist_id, position, name, stream_url, created_at, updated_at) VALUES ('c1', 'p1', 0, 'One', '', '', '');
		INSERT INTO recordings (id, channel_id, origin, title, channel_name, follow_guide, start_at, end_at, padding_before, padding_after, asked_at, effective_start, effective_end, created_at, updated_at)
			VALUES ('r1', 'c1', 'now', '', '', 0, '', '', 0, 0, '', '', '', '', '');
		INSERT INTO idempotency_keys (key, fingerprint, recording_id, created_at) VALUES ('k', x'04', 'r1', '')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = open(t.Context(), path, backups, migrationsTo(t, 6)); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for query, want := range map[string]string{
		`SELECT group_concat(id || ' ' || name, ', ') FROM (SELECT * FROM people ORDER BY id)`:                                                                                            "admin admin, d1 Tuner, d2 tuner d2, d3 Admin d3",
		`SELECT group_concat(person_id) FROM (SELECT * FROM devices ORDER BY id)`:                                                                                                         "d1,d2,d3",
		`SELECT group_concat(concat_ws(' ', playlist_id, person_id, name, client_ref, url, guide_url, connection_limit), ', ') FROM (SELECT * FROM playlist_people ORDER BY playlist_id)`: "p1 admin List ref http://iptv.example.invalid/ http://iptv.example.invalid/guide 2, p2 admin Other http://two.example.invalid/",
		`SELECT group_concat(recording_id || ' ' || person_id) FROM recording_people`:                                                                                                     "r1 admin",
		`SELECT count(*) FROM channels`:                 "1",
		`SELECT channel_id FROM recordings`:             "c1",
		`SELECT count(*) FROM pairing_codes`:            "0",
		`SELECT count(*) FROM pragma_foreign_key_check`: "0",
	} {
		var got string
		if err := s.DB().QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", query, got, err, want)
		}
	}
}

// The recordings went to the event stream, without their tables (decision
// 46).
func TestRecordingsOnTheStream(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "fr.db"), filepath.Join(t.TempDir(), "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var left string
	if err := s.DB().QueryRow(`SELECT coalesce(group_concat(name), '') FROM sqlite_schema WHERE name LIKE '%recording%' OR name LIKE 'idempotency%'`).Scan(&left); err != nil || left != "" {
		t.Errorf("%q, %v", left, err)
	}
}

// People and devices go to the stream (decision 47): their tables go, and so
// do the playlists of anybody but the admin, whom only the stream knows now.
func TestPeopleOnTheStream(t *testing.T) {
	dir := t.TempDir()
	path, backups := filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups")
	s, err := open(t.Context(), path, backups, migrationsTo(t, 7))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`
		INSERT INTO people (id, name, created_at) VALUES ('ada', 'Ada', '');
		INSERT INTO devices (id, name, token_hash, created_at, person_id) VALUES ('d1', 'Tuner', x'01', '', 'ada');
		INSERT INTO pairing_codes (code_hash, created_at, expires_at) VALUES (x'03', '', '');
		INSERT INTO playlists (id, url, created_at, updated_at, playlist_next_at, guide_next_at)
			VALUES ('p1', 'http://one.example.invalid/', '', '', '', ''), ('p2', 'http://two.example.invalid/', '', '', '', '');
		INSERT INTO playlist_people (playlist_id, person_id, name, client_ref, url, guide_url, connection_limit)
			VALUES ('p1', 'admin', 'Mine', 'ref', 'http://one.example.invalid/', NULL, 2), ('p1', 'ada', 'Hers', NULL, 'http://one.example.invalid/', NULL, NULL),
				('p2', 'ada', 'Ada''s', NULL, 'http://two.example.invalid/', NULL, NULL);
	`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(t.Context(), path, backups); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for q, want := range map[string]string{
		`SELECT coalesce(group_concat(name), '') FROM sqlite_schema WHERE name IN ('people', 'devices', 'pairing_codes', 'playlist_people_new')`: "",
		`SELECT group_concat(id) FROM playlists`: "p1",
		`SELECT group_concat(playlist_id || ' ' || person_id || ' ' || name || ' ' || client_ref || ' ' || connection_limit) FROM playlist_people`: "p1 admin Mine ref 2",
		`SELECT count(*) FROM pragma_foreign_key_list('playlist_people') WHERE "table" = 'people'`:                                                 "0",
	} {
		var got string
		if err := s.DB().QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", q, got, err, want)
		}
	}
	// Anybody's id will do now.
	if _, err := s.DB().Exec(`INSERT INTO playlist_people (playlist_id, person_id, name, url) VALUES ('p1', 'someone', 'X', 'http://one.example.invalid/')`); err != nil {
		t.Error(err)
	}
}
