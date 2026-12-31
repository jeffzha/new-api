package agencyopspush

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// Only the domestic distributor sender owns this transport. Never rotate a
// caller-supplied client, the shared default transport or ordinary usage pools.
type deliveryPool struct {
	transport *http.Transport
	mu        sync.Mutex
	next      time.Time
}

func newDeliveryClient(gateway, base string) (*http.Client, *deliveryPool) {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: time.Second,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if gateway != "gateway-production" || base != "https://ops.nexus-reach.com" {
		return client, nil
	}
	return client, &deliveryPool{transport: client.Transport.(*http.Transport)}
}

// IdleConnTimeout alone never expires a connection between frequent batches.
// Use the same interval as a reuse budget. An empty queue needs no wakeup:
// net/http already expires idle connections. Never cancel or resend a POST.
func (p *deliveryPool) rotate(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.next) {
		return
	}
	if !p.next.IsZero() {
		p.transport.CloseIdleConnections()
	}
	p.next = now.Add(p.transport.IdleConnTimeout)
}
