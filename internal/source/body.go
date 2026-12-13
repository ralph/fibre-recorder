package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
)

// body is a response body that outlives the call that opened it and fails
// with ErrStalled when a read waits longer than stallAfter. Only waiting
// reads count: a caller that takes its time isn't a stall.
type body struct {
	io.ReadCloser
	url     *url.URL // where it came from; secret
	status  int
	length  int   // Content-Length, 0 when the server doesn't say
	from    int64 // where a 206 answer starts (Content-Range), -1 when the server doesn't say
	clk     clock.Clock
	ctx     context.Context
	cancel  context.CancelCauseFunc
	waiting atomic.Int64 // when the pending read began (UnixNano), 0 without one
}

// open starts a request. Cancelling ctx ends it until open returns; after
// that, only during's ctx and Close do.
func open(ctx context.Context, f Fetcher, clk clock.Clock, req egress.Request) (*body, error) {
	bctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer stop()
	resp, err := f.Fetch(bctx, req)
	if err != nil {
		cancel(nil)
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, err
	}
	length, _ := strconv.Atoi(resp.Header.Get("Content-Length")) // egress checked it against the limit
	from := int64(-1)
	if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-", &from); err != nil {
		from = -1
	}
	b := &body{ReadCloser: resp.Body, url: resp.URL, status: resp.Status, length: max(0, length), from: from, clk: clk, ctx: bctx, cancel: cancel}
	go b.watch()
	return b, nil
}

// watch cancels the request when a read has waited for stallAfter.
func (b *body) watch() {
	left := stallAfter
	for wait(b.ctx, b.clk, left) == nil {
		left = stallAfter
		if since := b.waiting.Load(); since != 0 {
			left -= b.clk.Now().Sub(time.Unix(0, since))
			if left <= 0 {
				b.cancel(ErrStalled)
				return
			}
		}
	}
}

// Read implements io.Reader.
func (b *body) Read(p []byte) (int, error) {
	b.waiting.Store(b.clk.Now().UnixNano())
	n, err := b.ReadCloser.Read(p)
	b.waiting.Store(0)
	if err != nil && err != io.EOF && errors.Is(context.Cause(b.ctx), ErrStalled) {
		err = ErrStalled
	}
	return n, err
}

// all reads the whole body, in one piece of memory if its length is known.
func (b *body) all() ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(b.length + bytes.MinRead)
	_, err := buf.ReadFrom(b)
	return buf.Bytes(), err
}

// part reads a range of the body, also from a server that ignored the
// request for one and sends everything.
func (b *body) part(r hls.Range) ([]byte, error) {
	if b.status != http.StatusPartialContent {
		if _, err := io.CopyN(io.Discard, b, r.Offset); err != nil {
			return nil, noEOF(err)
		}
	} else if b.from >= 0 && b.from != r.Offset {
		return nil, errors.New("the server sent another range than asked for")
	}
	data := make([]byte, r.Length)
	_, err := io.ReadFull(b, data)
	return data, noEOF(err)
}

// noEOF turns the end of an answer that should have had more in it into an
// error that can't be taken for the end of the stream.
func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// during runs a read that ctx can interrupt, which ends the body.
func (b *body) during(ctx context.Context, read func() ([]byte, error)) ([]byte, error) {
	stop := context.AfterFunc(ctx, func() { b.cancel(context.Cause(ctx)) })
	defer stop()
	data, err := read()
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	return data, err
}

// Close ends the request.
func (b *body) Close() error {
	b.cancel(nil)
	return b.ReadCloser.Close()
}
