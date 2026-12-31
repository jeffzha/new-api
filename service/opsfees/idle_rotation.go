package opsfees

import (
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/service/opsclient"
)

// Each serial reader owns one transport. Never close a shared, substituted or
// default pool, and never replace the transport's one-connection limit.
type feeIdleRotation struct {
	pool *http.Transport
	next time.Time
}

func domesticFeePool(c *opsclient.Client) feeIdleRotation {
	if c.KeyID == "gateway-production" && c.BaseURL == "https://ops.nexus-reach.com" {
		if pool, ok := c.HTTP.Transport.(*http.Transport); ok && pool != http.DefaultTransport {
			return feeIdleRotation{pool: pool}
		}
	}
	return feeIdleRotation{}
}

func (r *feeIdleRotation) beforeRead(c *opsclient.Client, now time.Time) {
	if r.pool == nil || now.Before(r.next) || c.HTTP.Transport != r.pool ||
		c.BaseURL != "https://ops.nexus-reach.com" || c.KeyID != "gateway-production" {
		return
	}
	if !r.next.IsZero() {
		r.pool.CloseIdleConnections()
	}
	r.next = now.Add(time.Minute)
}
