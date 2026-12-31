package opsfees

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/service/opsclient"
)

func TestDomesticFeeIdleRotation(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{true: "h2", false: "h1"}[h2], func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != "GET" || r.Header.Get("X-Signature") == "" || r.Header.Get("X-Gateway-Id") != "gateway-production" || (r.ProtoMajor == 2) != h2 {
					t.Error("wrong request")
				}
				_, _ = w.Write([]byte(r.RemoteAddr))
			}))
			srv.EnableHTTP2 = h2
			srv.StartTLS()
			defer srv.Close()
			cfg := Config{BaseURL: "https://ops.nexus-reach.com", KeyID: "gateway-production", Secret: "local-test-only", Timeout: 3 * time.Second}
			w := New(nil, nil, cfg)
			start := time.Now()
			for _, p := range []*http.Transport{w.feedIdle.pool, w.recoveryIdle.pool} {
				if p == nil || p.MaxConnsPerHost != 1 || p.MaxIdleConnsPerHost != 1 {
					t.Fatal("missing dedicated pool")
				}
				p.Proxy = nil
				p.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				p.TLSClientConfig.ServerName = "example.com"
				p.ForceAttemptHTTP2 = h2
				p.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				}
				defer p.CloseIdleConnections()
			}
			get := func(c *opsclient.Client, pool *feeIdleRotation, path string, sec int) string {
				at := start.Add(time.Duration(sec) * time.Second)
				pool.beforeRead(c, at)
				b, err := c.Get(context.Background(), "/api/v1/catalog/v1/"+path, at)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			feed := func(s int) string { return get(w.Client, &w.feedIdle, "fees?since=123", s) }
			gaps := func(s int) string { return get(w.recoveryClient, &w.recoveryIdle, "charges/fixture", s) }
			a, b := feed(0), gaps(25)
			if a == b || feed(59) != a || feed(60) == a || gaps(61) != b || gaps(85) == b || requests.Load() != 6 {
				t.Fatal("unexpected reuse, interference, or extra request")
			}
			for _, c := range []*opsclient.Client{opsclient.New(cfg.BaseURL, "different", cfg.Secret, cfg.Timeout), opsclient.New(cfg.BaseURL+"/test", cfg.KeyID, cfg.Secret, cfg.Timeout)} {
				if domesticFeePool(c).pool != nil {
					t.Fatal("other deployment selected")
				}
			}
			w.Client.HTTP.Transport = http.DefaultTransport
			deadline := w.feedIdle.next
			w.feedIdle.beforeRead(w.Client, deadline)
			if w.feedIdle.next != deadline {
				t.Fatal("substituted transport selected")
			}
		})
	}
}
