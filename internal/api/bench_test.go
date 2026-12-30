package api

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// discard is a response that nobody reads.
type discard struct{ header http.Header }

func (d discard) Header() http.Header         { return d.header }
func (d discard) Write(b []byte) (int, error) { return len(b), nil }
func (d discard) WriteHeader(int)             {}

// BenchmarkWritePlaylist sends the playlist of a running recording, which
// each player loads again every few seconds.
func BenchmarkWritePlaylist(b *testing.B) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	for _, segments := range []int{100, 3600} { // minutes, and about four hours
		var s strings.Builder
		s.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
		for i := range segments {
			fmt.Fprintf(&s, "#EXTINF:%.6f,\n001/seg-%05d.m4s\n", 3.84+float64(i%7)/25, i)
		}
		list := []byte(s.String())
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				writePlaylist(discard{http.Header{}}, r, list)
			}
		})
	}
}

// failing is a client that went away.
type failing struct{ discard }

func (failing) Write([]byte) (int, error) { return 0, errors.New("gone") }

// The gzip writers are shared: a response never has anything of another one,
// also after a client that went away.
func TestWritePlaylistReusesWriters(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 20 {
				list := strings.Repeat(fmt.Sprintf("#%d.%d\n", i, j), 1+1000*(j%3))
				writePlaylist(failing{discard{http.Header{}}}, r, []byte(list))
				rec := httptest.NewRecorder()
				writePlaylist(rec, r, []byte(list))
				z, err := gzip.NewReader(rec.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if got, err := io.ReadAll(z); err != nil || string(got) != list {
					t.Errorf("%d.%d: %d bytes instead of %d, %v", i, j, len(got), len(list), err)
				}
			}
		})
	}
	wg.Wait()
}
