package opsclient

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// Share only the domestic reporters' own pool. Keep station policy, existing
// custom transports and redirects outside it. Never drain the global pool.
var reports = &reportPool{now: time.Now}

func UseDomesticReportPool(client *http.Client, gateway, origin string) {
	if client.Transport == nil && gateway == "gateway-production" && origin == "https://ops.nexus-reach.com" {
		if _, ok := http.DefaultTransport.(*http.Transport); ok {
			client.Transport = reports
		}
	}
}

func reportRequest(r *http.Request) bool {
	if r.URL.Scheme != "https" || r.URL.Host != "ops.nexus-reach.com" || (r.Host != "" && r.Host != r.URL.Host) || r.URL.User != nil || r.URL.RawPath != "" || r.Response != nil || r.Header.Get("X-Gateway-Id") != "gateway-production" {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/ingest/v1/usage-events", "/api/v1/gateway/provider-events/bulk":
		return r.Method == http.MethodPost
	case "/api/v1/catalog/v1/models", "/api/v1/catalog/v1/discounts":
		return r.Method == http.MethodGet
	}
	return false
}

type reportPool struct {
	mu      sync.Mutex
	now     func() time.Time
	current *generation
}
type generation struct {
	tr     *http.Transport
	until  time.Time
	active int
}

// New work never joins a retired HTTP/2 session. Keep the old transport
// alive through body consumption; close idle sockets after its last user.
func (p *reportPool) acquire(base *http.Transport) *generation {
	p.mu.Lock()
	now := p.now()
	old := p.current
	if old == nil || !now.Before(old.until) {
		p.current = &generation{tr: base.Clone(), until: now.Add(60 * time.Second)}
	}
	g := p.current
	g.active++
	closeOld := old != nil && old != g && old.active == 0
	p.mu.Unlock()
	if closeOld {
		old.tr.CloseIdleConnections()
	}
	return g
}
func (p *reportPool) release(g *generation) {
	p.mu.Lock()
	g.active--
	closeOld := g.active == 0 && g != p.current
	p.mu.Unlock()
	if closeOld {
		g.tr.CloseIdleConnections()
	}
}
func (p *reportPool) RoundTrip(r *http.Request) (*http.Response, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || !reportRequest(r) {
		return http.DefaultTransport.RoundTrip(r)
	}
	return p.send(base, r)
}
func (p *reportPool) send(base *http.Transport, r *http.Request) (*http.Response, error) {
	g := p.acquire(base)
	res, err := g.tr.RoundTrip(r)
	if err != nil || res.Body == nil || res.Body == http.NoBody {
		p.release(g)
		return res, err
	}
	res.Body = &reportBody{ReadCloser: res.Body, done: sync.OnceFunc(func() { p.release(g) })}
	return res, nil
}

type reportBody struct {
	io.ReadCloser
	done func()
}

func (b *reportBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if err == io.EOF {
		b.done()
	}
	return n, err
}
func (b *reportBody) Close() error { err := b.ReadCloser.Close(); b.done(); return err }
