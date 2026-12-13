// Package playback hands out recordings to players (spec §7.1). A session is
// a secret path to one recording, since players can't send a token.
package playback

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/recorder"
)

const (
	// A session ends this long after it was last used,
	idle = 6 * time.Hour
	// and at the latest this long after it began.
	longest = 24 * time.Hour
	// MaxSessions is far more than anybody watches: it only keeps a broken
	// client from filling the memory.
	MaxSessions = 1000
)

// IndexFile is the playlist of every session.
const IndexFile = "index.m3u8"

var (
	// ErrNotFound is a session that doesn't exist or has ended, or a file
	// that it doesn't have.
	ErrNotFound = errors.New("not found")
	// ErrNoMedia is a recording with nothing to play.
	ErrNoMedia = errors.New("there's nothing to play")
	// ErrTooMany means that there are MaxSessions already.
	ErrTooMany = errors.New("there are too many playback sessions")
)

// Sessions keeps the playback sessions. They are gone after a restart:
// clients ask for a new one then.
type Sessions struct {
	root func() string
	clk  clock.Clock

	mu       sync.Mutex
	sessions map[[sha256.Size]byte]*session // by the token's hash
}

type session struct {
	recording, dir, device string
	runs                   bool      // it plays the runs, not the finished files
	until, last            time.Time // when it ends if it isn't used, and in any case
	ended                  bool
}

// New returns Sessions for the recordings below the folder root.
func New(root func() string, clk clock.Clock) *Sessions {
	return &Sessions{root: root, clk: clk, sessions: map[[sha256.Size]byte]*session{}}
}

// Recording is what a session is for.
type Recording struct {
	ID  string
	Dir string // relative to the root
}

// Session is a new session.
type Session struct {
	Token   string // a secret
	Expires time.Time
	Live    bool // it's still being recorded: the playlist grows
}

// Create starts a session for the paired device, or the admin if that's "".
func (s *Sessions) Create(r Recording, device string) (Session, error) {
	b := make([]byte, 16)
	rand.Read(b) // never fails
	token := base64.RawURLEncoding.EncodeToString(b)
	key := sha256.Sum256([]byte(token))

	now := s.clk.Now()
	// The runs are claimed first and looked for then: whoever deletes them
	// sees that, or they are gone and there are files instead.
	n := &session{recording: r.ID, dir: r.Dir, device: device, runs: true, until: now.Add(idle), last: now.Add(longest)}
	s.mu.Lock()
	s.sweep(now)
	if len(s.sessions) >= MaxSessions {
		s.mu.Unlock()
		return Session{}, ErrTooMany
	}
	s.sessions[key] = n
	s.mu.Unlock()

	runs, live, err := s.look(r.Dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	n.runs = runs
	if err != nil {
		delete(s.sessions, key)
		return Session{}, err
	}
	return Session{Token: token, Expires: n.until, Live: live}, nil
}

// look finds out what there is to play in a recording's folder: its runs, or
// the finished files.
func (s *Sessions) look(dir string) (runs, live bool, err error) {
	root, err := s.open(dir)
	if err != nil {
		return false, false, err
	}
	defer root.Close()
	if _, err := root.Stat(finalize.IndexFile); err == nil {
		return false, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, false, err
	}
	b, err := root.ReadFile(recorder.LiveFile)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !bytes.Contains(b, []byte("#EXTINF")) {
		err = ErrNoMedia
	}
	return true, !bytes.Contains(b, []byte("#EXT-X-ENDLIST")), err
}

// open opens a recording's folder. Nothing outside of it can be reached
// through that, not even by a link.
func (s *Sessions) open(dir string) (*os.Root, error) {
	if dir == "" || dir == "." {
		return nil, ErrNoMedia
	}
	all, err := os.OpenRoot(s.root())
	if err == nil {
		defer all.Close()
		var root *os.Root
		if root, err = all.OpenRoot(filepath.FromSlash(dir)); err == nil {
			return root, nil
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrNoMedia
	}
	return nil, err
}

// sweep forgets the sessions that have ended. s.mu is held.
func (s *Sessions) sweep(now time.Time) {
	s.end(func(n *session) bool { return !now.Before(n.until) })
}

// end ends sessions. s.mu is held.
func (s *Sessions) end(which func(*session) bool) {
	maps.DeleteFunc(s.sessions, func(_ [sha256.Size]byte, n *session) bool {
		n.ended = n.ended || which(n)
		return n.ended
	})
}

// EndDevice ends the sessions of a device that was revoked, also in the
// middle of a file.
func (s *Sessions) EndDevice(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end(func(n *session) bool { return n.device == id })
}

// End ends the sessions of a recording that is deleted.
func (s *Sessions) End(recording string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end(func(n *session) bool { return n.recording == recording })
}

// Watched reports whether somebody may still play a recording's runs.
func (s *Sessions) Watched(recording string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(s.clk.Now())
	for _, n := range s.sessions {
		if n.runs && n.recording == recording {
			return true
		}
	}
	return false
}

// use extends a session, and reports false if it has ended.
func (s *Sessions) use(n *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clk.Now()
	if n.ended || !now.Before(n.until) {
		return false
	}
	if n.until = now.Add(idle); n.until.After(n.last) {
		n.until = n.last
	}
	return true
}

var (
	runFile  = regexp.MustCompile(`^[0-9]{3,}/(init\.mp4|seg-[0-9]{5,}\.m4s)$`)
	partFile = regexp.MustCompile(`^(recording|part[0-9]+)\.mp4$`)
)

// File opens one of a session's files: the playlist, what it lists, and the
// video files once they are there.
func (s *Sessions) File(token, name string) (*File, error) {
	s.mu.Lock()
	n := s.sessions[sha256.Sum256([]byte(token))]
	s.mu.Unlock()
	if n == nil || !s.use(n) {
		return nil, ErrNotFound
	}
	switch {
	case partFile.MatchString(name):
	case name == IndexFile && !n.runs:
		name = finalize.IndexFile
	case name == IndexFile:
		name = recorder.LiveFile
	case n.runs && runFile.MatchString(name):
		// They are next to the playlist.
		name = path.Join(path.Dir(recorder.LiveFile), name)
	default:
		return nil, ErrNotFound
	}
	f, info, err := s.file(n.dir, name)
	if err != nil {
		return nil, err
	}
	return &File{f: f, sessions: s, session: n, Modified: info.ModTime()}, nil
}

// Thumbnail opens a recording's picture, for which it takes no session.
func (s *Sessions) Thumbnail(dir string) (*os.File, time.Time, error) {
	f, info, err := s.file(dir, finalize.ThumbnailFile)
	if err != nil {
		return nil, time.Time{}, err
	}
	return f, info.ModTime(), nil
}

// file opens a file in a recording's folder.
func (s *Sessions) file(dir, name string) (*os.File, fs.FileInfo, error) {
	root, err := s.open(dir)
	if errors.Is(err, ErrNoMedia) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// File is an open file of a session. Reading it keeps the session going, and
// fails once that has ended.
type File struct {
	Modified time.Time

	f        *os.File
	sessions *Sessions
	session  *session
}

func (f *File) Read(p []byte) (int, error) {
	if !f.sessions.use(f.session) {
		return 0, ErrNotFound
	}
	return f.f.Read(p)
}

func (f *File) Seek(offset int64, whence int) (int64, error) { return f.f.Seek(offset, whence) }
func (f *File) Close() error                                 { return f.f.Close() }

var _ io.ReadSeekCloser = (*File)(nil)
