package events

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// A snapshot is a tar archive with two files for each stream of the log:
// <name>.json, its configuration and state as JetStream's restore request
// takes them, and <name>.arc.s2, the stream itself as JetStream's snapshot
// API sends it (the archive format of server 2.15). The `nats` tool reads
// them too: `nats stream restore` takes such a pair as a folder, with the
// files named backup.json and stream.arc.s2.
const (
	metaSuffix = ".json"
	dataSuffix = ".arc.s2"
	chunkSize  = 128 << 10
	apiTimeout = 10 * time.Second
	// restoreTimeout is how long the server may take to rebuild a stream
	// from the chunks: 2 s for 100,000 events on a NAS.
	restoreTimeout = 10 * time.Minute
)

// apiError is the error in an answer of JetStream's API.
type apiError struct {
	Error *struct {
		Code        int    `json:"code"`
		Description string `json:"description"`
	} `json:"error"`
}

func (a apiError) err() error {
	if a.Error == nil {
		return nil
	}
	return fmt.Errorf("events: %s (%d)", a.Error.Description, a.Error.Code)
}

// request asks JetStream's API and decodes the answer into v, which embeds
// apiError.
func (l *Log) request(ctx context.Context, subject string, body any, v interface{ err() error }) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	m, err := l.nc.RequestWithContext(ctx, subject, data)
	if err != nil {
		return fmt.Errorf("events: %s: %w", subject, err)
	}
	if err := json.Unmarshal(m.Data, v); err != nil {
		return fmt.Errorf("events: %s: %w", subject, err)
	}
	return v.err()
}

// Snapshot writes every stream of the log to w, while it takes events.
func (l *Log) Snapshot(ctx context.Context, w io.Writer) error {
	l.purging.Lock()
	defer l.purging.Unlock()
	tw := tar.NewWriter(w)
	names := l.js.StreamNames(ctx)
	for name := range names.Name() {
		meta, data, err := l.snapshot(ctx, name)
		if err != nil {
			return err
		}
		for _, f := range []struct {
			name string
			data []byte
		}{{name + metaSuffix, meta}, {name + dataSuffix, data}} {
			if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.data)), ModTime: time.Now()}); err != nil {
				return err
			}
			if _, err := tw.Write(f.data); err != nil {
				return err
			}
		}
	}
	if err := names.Err(); err != nil {
		return fmt.Errorf("events: %w", err)
	}
	return tw.Close()
}

// snapshot asks the server for one stream: its configuration and state,
// then the stream in chunks, the last one empty.
func (l *Log) snapshot(ctx context.Context, name string) (meta, data []byte, err error) {
	inbox := l.nc.NewRespInbox()
	sub, err := l.nc.SubscribeSync(inbox)
	if err != nil {
		return nil, nil, fmt.Errorf("events: %w", err)
	}
	defer sub.Unsubscribe()
	// The chunks wait here, however many there are: the stream is small.
	if err := sub.SetPendingLimits(-1, -1); err != nil {
		return nil, nil, fmt.Errorf("events: %w", err)
	}
	var resp struct {
		apiError
		Config json.RawMessage `json:"config"`
		State  json.RawMessage `json:"state"`
	}
	req := map[string]any{"deliver_subject": inbox, "no_consumers": true, "chunk_size": chunkSize}
	if err := l.request(ctx, "$JS.API.STREAM.SNAPSHOT."+name, req, &resp); err != nil {
		return nil, nil, err
	}
	if meta, err = json.Marshal(map[string]json.RawMessage{"config": resp.Config, "state": resp.State}); err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	for {
		m, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("events: snapshot of %s: %w", name, err)
		}
		if len(m.Data) == 0 {
			if s := m.Header.Get("Status"); s != "" && s != "204" {
				return nil, nil, fmt.Errorf("events: snapshot of %s: %s %s", name, s, m.Header.Get("Description"))
			}
			return meta, buf.Bytes(), nil
		}
		buf.Write(m.Data)
		if m.Reply != "" { // flow control: the server waits for this
			if err := m.Respond(nil); err != nil {
				return nil, nil, fmt.Errorf("events: %w", err)
			}
		}
	}
}

// Restore fills the log from a snapshot. The log must be new: nothing was
// ever written to it, and nothing follows it yet. A snapshot that isn't one
// is refused first; a restore that fails later leaves the log unusable, so
// restore into a new folder and keep it only once this has returned.
func (l *Log) Restore(ctx context.Context, r io.Reader) error {
	info, err := l.stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("events: %w", err)
	}
	if info.State.LastSeq > 0 {
		return errors.New("events: the log isn't new")
	}
	files := map[string][]byte{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("events: the snapshot: %w", err)
		}
		if files[h.Name], err = io.ReadAll(tr); err != nil {
			return fmt.Errorf("events: the snapshot: %w", err)
		}
	}
	if _, ok := files[Stream+metaSuffix]; !ok {
		return fmt.Errorf("events: the snapshot has no %s", Stream)
	}
	var streams []string
	for name := range files {
		if stream, ok := strings.CutSuffix(name, metaSuffix); ok {
			if _, ok := files[stream+dataSuffix]; !ok {
				return fmt.Errorf("events: the snapshot has no %s", stream+dataSuffix)
			}
			streams = append(streams, stream)
		}
	}
	// The empty stream Open made gives way to the one in the snapshot.
	if err := l.js.DeleteStream(ctx, Stream); err != nil {
		return fmt.Errorf("events: %w", err)
	}
	for _, stream := range streams {
		if err := l.restore(ctx, stream, files[stream+metaSuffix], files[stream+dataSuffix]); err != nil {
			return err
		}
	}
	// A newer recorder may have changed the stream's configuration.
	if l.stream, err = l.js.CreateOrUpdateStream(ctx, streamConfig()); err != nil {
		return fmt.Errorf("events: %w", err)
	}
	return nil
}

// restore sends one stream to the server in chunks, each one answered, then
// an empty one, answered when the stream is back.
func (l *Log) restore(ctx context.Context, name string, meta, data []byte) error {
	var resp struct {
		apiError
		DeliverSubject string `json:"deliver_subject"`
	}
	if err := l.request(ctx, "$JS.API.STREAM.RESTORE."+name, json.RawMessage(meta), &resp); err != nil {
		return err
	}
	send := func(chunk []byte, timeout time.Duration) error {
		var a apiError
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		m, err := l.nc.RequestWithContext(ctx, resp.DeliverSubject, chunk)
		if err != nil {
			return fmt.Errorf("events: restoring %s: %w", name, err)
		}
		if len(m.Data) > 0 {
			if err := json.Unmarshal(m.Data, &a); err != nil {
				return fmt.Errorf("events: restoring %s: %w", name, err)
			}
		}
		return a.err()
	}
	size := min(chunkSize, int(l.nc.MaxPayload()))
	for len(data) > 0 {
		n := min(size, len(data))
		if err := send(data[:n], apiTimeout); err != nil {
			return err
		}
		data = data[n:]
	}
	return send(nil, restoreTimeout)
}
