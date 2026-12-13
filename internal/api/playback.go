package api

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/scheduler"
)

// mediaPath is where the playback sessions are, followed by the token.
const mediaPath = "/media/s/"

func (s *server) startPlayback(w http.ResponseWriter, r *http.Request) {
	rec, _, err := s.Recordings.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	switch rec.Status {
	case scheduler.StatusScheduled:
		problem(w, http.StatusConflict, codeInvalidState, "the recording hasn't started yet")
		return
	case scheduler.StatusFailed, scheduler.StatusCancelled:
		problem(w, http.StatusConflict, codeInvalidState, "the recording has nothing to play")
		return
	}
	device := caller(r).DeviceID
	session, err := s.Playback.Create(playback.Recording{ID: rec.ID, Dir: rec.Dir}, device)
	switch {
	case errors.Is(err, playback.ErrNoMedia):
		problem(w, http.StatusConflict, codeInvalidState, "the recording has nothing to play yet")
		return
	case errors.Is(err, playback.ErrTooMany):
		problem(w, http.StatusConflict, codeLimitReached, err.Error())
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	if device != "" {
		// It may have been revoked since it was let in.
		active, err := s.Auth.Active(r.Context(), device)
		if err != nil || !active {
			s.Playback.EndDevice(device)
			if err != nil {
				s.internalError(w, r, err)
			} else {
				problem(w, http.StatusUnauthorized, codeTokenInvalid, "the token is unknown or was revoked")
			}
			return
		}
	}
	s.Log.Info("playback", "recording", rec.ID, "live", session.Live, "by", caller(r).String())
	writeJSON(w, http.StatusCreated, struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
		Format    string    `json:"format"`
		Live      bool      `json:"live"`
	}{mediaPath + session.Token + "/" + playback.IndexFile, session.Expires.UTC(), "hls", session.Live})
}

// media serves the files of a playback session. Its token is in the path, so
// the path must never be logged.
func (s *server) media(w http.ResponseWriter, r *http.Request) {
	name := path.Join(r.PathValue("run"), r.PathValue("file"))
	f, err := s.Playback.File(r.PathValue("session"), name)
	if errors.Is(err, playback.ErrNotFound) {
		problem(w, http.StatusNotFound, codeNotFound, "the session has ended, or has no such file")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	defer f.Close()
	w.Header().Set("Cache-Control", "no-store") // neither what's in it nor its URL
	if name == playback.IndexFile {
		b, err := io.ReadAll(f)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		writePlaylist(w, r, b)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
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
	z := gzip.NewWriter(w)
	z.Write(b)
	z.Close()
}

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
	rec, _, err := s.Recordings.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	f, made, err := s.Playback.Thumbnail(rec.Dir)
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
	http.ServeContent(w, r, "", made, f)
}
