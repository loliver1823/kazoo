package backend

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// contextHTTPBaseTransport carries the requests of context-bound clients.
// A variable so tests can observe them without the network.
var contextHTTPBaseTransport http.RoundTripper = http.DefaultTransport

// NewContextHTTPClient returns a client whose every request — dial,
// headers and body — stops when ctx is cancelled or its deadline passes,
// in addition to the client's own timeout. It lets code that builds and
// passes around *http.Client values honour one operation's cancellation
// without threading a context through every helper.
func NewContextHTTPClient(ctx context.Context, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &boundTransport{ctx: ctx, base: contextHTTPBaseTransport},
	}
}

type boundTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t *boundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.ctx.Err(); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	// The request keeps its own context (which carries the client's
	// timeout) and is additionally cancelled with t.ctx.
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, release: func() { stop(); cancel() }}
	return resp, nil
}

// releaseOnClose frees the per-request cancellation once the body is done.
type releaseOnClose struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
