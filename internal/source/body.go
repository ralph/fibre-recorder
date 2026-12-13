package source

import (
	"context"
	"errors"
	"io"
	"net/url"
	"sync/atomic"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
)

// body is a response body that outlives the call that opened it and fails
// with ErrStalled when a read waits longer than stallAfter. Only waiting
// reads count: a caller that takes its time isn't a stall.
type body struct {
	io.ReadCloser
	url     *url.URL // where it came from; secret
	status  int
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
	b := &body{ReadCloser: resp.Body, url: resp.URL, status: resp.Status, clk: clk, ctx: bctx, cancel: cancel}
	go b.watch()
	return b, nil
}

// watch cancels the request when a read has waited for stallAfter.
func (b *body) watch() {
	wait := stallAfter
	for {
		select {
		case <-b.clk.After(wait):
		case <-b.ctx.Done():
			return
		}
		wait = stallAfter
		if since := b.waiting.Load(); since != 0 {
			wait -= b.clk.Now().Sub(time.Unix(0, since))
			if wait <= 0 {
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
