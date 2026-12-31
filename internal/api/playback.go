package api

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/scheduler"
)

// mediaPath is where the playback sessions are, followed by the token.
const mediaPath = "/media/s/"

func (s *server) startPlayback(w http.ResponseWriter, r *http.Request) {
	rec, _, err := s.Recordings.Get(r.Context(), by(r), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	if rec.Status() == scheduler.StatusDeleting {
		problem(w, http.StatusConflict, codeInvalidState, "the recording is being deleted")
		return
	}
	position, err := s.Recordings.Position(r.Context(), by(r), rec.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	// What is there is on the disk, whatever the state.
	session, err := s.Playback.Create(playback.Recording{ID: rec.ID, Dir: rec.Dir}, caller(r).DeviceID)
	switch {
	case errors.Is(err, playback.ErrNoMedia):
		problem(w, http.StatusConflict, codeInvalidState, "the recording has nothing to play (yet)")
		return
	case errors.Is(err, playback.ErrRevoked):
		tokenInvalid(w)
		return
	case errors.Is(err, playback.ErrTooMany):
		problem(w, http.StatusConflict, codeLimitReached, err.Error())
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("playback", "recording", rec.ID, "live", session.Live, "by", caller(r).String())
	writeJSON(w, http.StatusCreated, struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
		Format    string    `json:"format"`
		Live      bool      `json:"live"`
		Position  float64   `json:"position_seconds"`
	}{mediaPath + session.Token + "/" + session.Playlist, session.Expires.UTC(), "hls", session.Live, position.Seconds()})
}

// setPosition keeps how far the caller has watched a recording (decision 55).
func (s *server) setPosition(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Seconds *float64 `json:"seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	at := secondsIn(in.Seconds)
	if at == nil || *in.Seconds < 0 { // here, too: a tiny one would be rounded to 0
		problem(w, http.StatusBadRequest, codeInvalidRequest, "seconds must be there, and not negative")
		return
	}
	if err := s.Recordings.SetPosition(r.Context(), by(r), r.PathValue("id"), *at); err != nil {
		s.recordingError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// media serves the files of a playback session. Its token is in the path, so
// the path must never be logged.
func (s *server) media(w http.ResponseWriter, r *http.Request) {
	name := path.Join(r.PathValue("run"), r.PathValue("file"))
	f, err := s.Playback.File(r.PathValue("session"), name, func() {
		http.NewResponseController(w).SetWriteDeadline(time.Unix(1, 0))
	})
	var list []byte
	isList := path.Ext(name) == ".m3u8"
	if err == nil {
		defer f.Close()
		if isList {
			list, err = io.ReadAll(f)
		}
	}
	if errors.Is(err, playback.ErrNotFound) {
		problem(w, http.StatusNotFound, codeNotFound, "the session has ended, or has no such file")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store") // neither what's in it nor its URL
	if isList {
		writePlaylist(w, r, list)
		return
	}
	kind := "video/mp4"
	if path.Ext(name) == ".vtt" {
		kind = "text/vtt; charset=utf-8"
	}
	w.Header().Set("Content-Type", kind)
	http.ServeContent(w, r, "", f.Modified, f)
}

// writePlaylist sends a playlist, compressed if the client can read that: a
// player loads the one of a running recording again every few seconds, and
// after some hours it's long.
func writePlaylist(w http.ResponseWriter, r *http.Request, b []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl")
	h.Set("Vary", "Accept-Encoding")
	if !acceptsGzip(r) {
		w.Write(b)
		return
	}
	h.Set("Content-Encoding", "gzip")
	z := gzipWriters.Get().(*gzip.Writer)
	z.Reset(w)
	z.Write(b)
	z.Close()
	z.Reset(io.Discard) // the pool doesn't keep the response
	gzipWriters.Put(z)
}

// gzipWriters are used again: each takes about 1 MB, whatever it compresses,
// and every player loads the playlist of a running recording again and again.
var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func acceptsGzip(r *http.Request) bool {
	for _, v := range strings.Split(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		name, params, _ := strings.Cut(v, ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			_, q, ok := strings.Cut(params, "=")
			weight, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
			return !ok || err == nil && weight > 0
		}
	}
	return false
}

func (s *server) thumbnail(w http.ResponseWriter, r *http.Request) {
	rec, _, err := s.Recordings.Get(r.Context(), by(r), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	f, info, err := s.Playback.Thumbnail(rec.Dir)
	if errors.Is(err, playback.ErrNotFound) {
		problem(w, http.StatusNotFound, codeNotFound, "there's no thumbnail (yet)")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400") // it stays as it is
	http.ServeContent(w, r, "", info.ModTime(), f)
}
