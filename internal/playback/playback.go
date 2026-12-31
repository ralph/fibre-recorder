// Package playback hands out recordings to players (spec §7.1). A session is
// a secret path to one recording, since players can't send a token.
package playback

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/recorder"
)

const (
	// A session ends this long after it was last used,
	idle = 6 * time.Hour
	// and at the latest this long after it began.
	longest = 24 * time.Hour
	// A session that plays the runs of a finished recording keeps them only
	// while it is used: they are the recording a second time. Longer than
	// a player buffers ahead, so one that plays on isn't cut off.
	runsIdle = 5 * time.Minute
	// MaxSessions is far more than anybody watches: it only keeps a broken
	// client from filling the memory.
	MaxSessions = 1000
)

// IndexFile is the playlist of the video, in every session.
const IndexFile = finalize.IndexFile

var (
	// ErrNotFound is a session that doesn't exist or has ended, or a file
	// that it doesn't have.
	ErrNotFound = errors.New("not found")
	// ErrNoMedia is a recording with nothing to play.
	ErrNoMedia = errors.New("there's nothing to play")
	// ErrRevoked is a device that was revoked since its request was let in.
	ErrRevoked = errors.New("the device was revoked")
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
	// gone are the devices that were revoked and the recordings that were
	// deleted. Their ids are never used again.
	gone map[string]bool
}

type session struct {
	recording, dir, device string
	runs                   bool                // it plays the runs, not the finished files
	used, until, last      time.Time           // when it was last used, when it ends if it isn't, and in any case
	files                  map[*os.File]func() // that are open, and what stops sending them
}

// New returns Sessions for the recordings below the folder root.
func New(root func() string, clk clock.Clock) *Sessions {
	return &Sessions{root: root, clk: clk, sessions: map[[sha256.Size]byte]*session{}, gone: map[string]bool{}}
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
	// Playlist is the file to play: IndexFile, or the master playlist if
	// there are subtitles.
	Playlist string
}

// Create starts a session for the paired device, or the admin if that's "".
func (s *Sessions) Create(r Recording, device string) (Session, error) {
	token := rand.Text() // at least 128 bits
	key := sha256.Sum256([]byte(token))
	now := s.clk.Now()
	// The runs are claimed first and looked for then: whoever deletes them
	// sees that, or they are gone and there are files instead.
	n := &session{recording: r.ID, dir: r.Dir, device: device, runs: true, used: now, until: now.Add(idle), last: now.Add(longest), files: map[*os.File]func(){}}
	if err := s.add(key, n, now); err != nil {
		return Session{}, err
	}
	list, runs, live, err := s.look(r.Dir)
	s.mu.Lock()
	n.runs = runs
	if err == nil {
		err = s.refused(n) // it may have ended already
	}
	// If looking took long, the runs may have been let go meanwhile; the
	// files are there then.
	ended := err == nil && n.until.IsZero()
	if err != nil || ended {
		delete(s.sessions, key)
	}
	s.mu.Unlock()
	if ended {
		return s.Create(r, device)
	}
	if err != nil {
		return Session{}, err
	}
	return Session{Token: token, Expires: now.Add(idle), Live: live, Playlist: list}, nil
}

func (s *Sessions) add(key [sha256.Size]byte, n *session, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refused(n); err != nil {
		return err
	}
	s.sweep(now)
	if len(s.sessions) >= MaxSessions {
		return ErrTooMany
	}
	s.sessions[key] = n
	return nil
}

// refused says why a session can't be, if it can't. s.mu is held.
func (s *Sessions) refused(n *session) error {
	switch {
	case s.gone[n.device]:
		return ErrRevoked
	case s.gone[n.recording]:
		return ErrNoMedia
	}
	return nil
}

// look finds out what there is to play in a recording's folder: its runs, or
// the finished files, and by which playlist.
func (s *Sessions) look(dir string) (list string, runs, live bool, err error) {
	root, err := s.open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, false, ErrNoMedia
	}
	if err != nil {
		return "", false, false, err
	}
	defer root.Close()
	if _, err := root.Stat(finalize.IndexFile); err == nil {
		if _, err := root.Stat(finalize.MasterFile); err == nil {
			return finalize.MasterFile, false, false, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", false, false, err
		}
		return IndexFile, false, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, false, err
	}
	b, err := root.ReadFile(recorder.LiveFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false, false, err
	}
	media, ended := recorder.LiveState(b)
	if !media {
		return "", false, false, ErrNoMedia
	}
	return IndexFile, true, !ended, nil
}

// open opens a recording's folder. Nothing outside of it can be reached
// through that, not even by a link.
func (s *Sessions) open(dir string) (*os.Root, error) {
	if dir == "" || dir == "." {
		return nil, fs.ErrNotExist
	}
	all, err := os.OpenRoot(s.root())
	if err != nil {
		return nil, err
	}
	defer all.Close()
	return all.OpenRoot(filepath.FromSlash(dir))
}

// sweep forgets the sessions that have ended. s.mu is held.
func (s *Sessions) sweep(now time.Time) {
	s.end(func(n *session) bool { return !now.Before(n.until) })
}

// end ends sessions. s.mu is held.
func (s *Sessions) end(which func(*session) bool) {
	maps.DeleteFunc(s.sessions, func(_ [sha256.Size]byte, n *session) bool {
		if !which(n) {
			return false
		}
		n.until = time.Time{}
		// A client that has stopped reading would keep them open, and then
		// a network folder can't be deleted.
		for f, stop := range n.files {
			stop()
			f.Close()
		}
		return true
	})
}

// EndDevice ends the sessions of a device that was revoked, also in the
// middle of a file. It gets no new ones.
func (s *Sessions) EndDevice(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gone[id] = true
	s.end(func(n *session) bool { return n.device == id })
}

// End ends the sessions of a recording that is deleted. It gets no new ones,
// even if its files can't be deleted: some of them may be gone.
func (s *Sessions) End(recording string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gone[recording] = true
	s.end(func(n *session) bool { return n.recording == recording })
}

// RunsPlayed reports whether somebody still plays a finished recording's
// runs, which can be deleted once nobody does. It ends the sessions that play
// them but haven't been used for runsIdle: a player that was paused gets a
// 404 when it goes on, and a new session plays the finished files from there.
// Call it only once the recording is finished: before, it would end the
// sessions of paused players that the runs are all there is for.
func (s *Sessions) RunsPlayed(recording string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clk.Now()
	s.sweep(now)
	s.end(func(n *session) bool {
		return n.runs && n.recording == recording && now.Sub(n.used) >= runsIdle
	})
	for _, n := range s.sessions {
		if n.runs && n.recording == recording {
			return true
		}
	}
	return false
}

// use extends a session, and reports false if it has ended. A file that is
// read is played; asking for one counts only once it is open, so a player
// that asks for what isn't there doesn't keep the runs.
func (s *Sessions) use(n *session, played bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clk.Now()
	if !now.Before(n.until) {
		return false
	}
	if played {
		n.used = now
	}
	if n.until = now.Add(idle); n.until.After(n.last) {
		n.until = n.last
	}
	return true
}

// File opens one of a session's files: the playlist, what it lists, and the
// video files once they are there. stop is called if the session ends before
// the file is closed: whoever sends it may be waiting for the client.
func (s *Sessions) File(token, name string, stop func()) (*File, error) {
	s.mu.Lock()
	n := s.sessions[sha256.Sum256([]byte(token))]
	s.mu.Unlock()
	if n == nil || !s.use(n, false) {
		return nil, ErrNotFound
	}
	run, isRun := recorder.RunFile(name)
	switch {
	case finalize.IsPart(name), finalize.IsSubtitles(name), name == finalize.MasterFile:
	case name == IndexFile:
		if n.runs {
			name = recorder.LiveFile
		}
	case n.runs && isRun:
		name = run
	default:
		return nil, ErrNotFound
	}
	f, info, err := s.file(n.dir, name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n.until.IsZero() { // it was ended meanwhile
		f.Close()
		return nil, ErrNotFound
	}
	n.files[f] = stop
	n.used = s.clk.Now()
	return &File{f: f, sessions: s, session: n, Modified: info.ModTime()}, nil
}

// Thumbnail opens a recording's picture, for which it takes no session.
func (s *Sessions) Thumbnail(dir string) (*os.File, fs.FileInfo, error) {
	return s.file(dir, finalize.ThumbnailFile)
}

// file opens a file in a recording's folder.
func (s *Sessions) file(dir, name string) (_ *os.File, _ fs.FileInfo, err error) {
	defer func() {
		if errors.Is(err, fs.ErrNotExist) {
			err = ErrNotFound
		}
	}()
	root, err := s.open(dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrNotFound
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// File is an open file of a session. Reading it keeps the session going, and
// fails with ErrNotFound once that has ended. That rules out sendfile, which costs some CPU
// in a fast download and nothing that matters while playing.
type File struct {
	Modified time.Time

	f        *os.File
	sessions *Sessions
	session  *session
}

func (f *File) Read(p []byte) (int, error) {
	if !f.sessions.use(f.session, true) {
		return 0, ErrNotFound
	}
	n, err := f.f.Read(p)
	if errors.Is(err, os.ErrClosed) { // the session has just ended
		err = ErrNotFound
	}
	return n, err
}

func (f *File) Seek(offset int64, whence int) (int64, error) { return f.f.Seek(offset, whence) }

func (f *File) Close() error {
	f.sessions.mu.Lock()
	defer f.sessions.mu.Unlock()
	delete(f.session.files, f.f)
	return f.f.Close()
}

var _ io.ReadSeekCloser = (*File)(nil)
