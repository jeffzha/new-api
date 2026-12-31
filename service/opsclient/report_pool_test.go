package opsclient

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportPoolScope(t *testing.T) {
	const cn = "https://ops.nexus-reach.com"
	for _, v := range []struct {
		gateway, origin string
		custom, match   bool
	}{{"gateway-production", cn, false, true}, {"gateway-other", cn, false, false}, {"", cn, false, false}, {"gateway-production", cn, true, false}, {"gateway-production", cn + ".invalid", false, false}} {
		c := &http.Client{}
		if v.custom {
			c.Transport = &http.Transport{}
		}
		before := c.Transport
		UseDomesticReportPool(c, v.gateway, v.origin)
		assert.Equal(t, v.match, c.Transport == reports, v)
		if !v.match {
			assert.True(t, c.Transport == before, v)
		}
	}
	for _, path := range []string{"/api/v1/ingest/v1/usage-events", "/api/v1/gateway/provider-events/bulk", "/api/v1/catalog/v1/models", "/api/v1/catalog/v1/discounts", "/api/v1/catalog/v1/wallet-reservations", "/api/v1/catalog/v1/fees", "/api/v1/catalog/v1/charges/f1", "/api/v1/catalog/v1/balances", "/v1/chat/completions"} {
		for _, method := range []string{"GET", "POST"} {
			r, err := http.NewRequest(method, cn+path, nil)
			require.NoError(t, err)
			r.Header.Set("X-Gateway-Id", "gateway-production")
			want := method == "POST" && (strings.HasSuffix(path, "bulk") || strings.HasSuffix(path, "usage-events")) || method == "GET" && (strings.HasSuffix(path, "models") || strings.HasSuffix(path, "discounts"))
			assert.Equal(t, want, reportRequest(r), method, path)
			r.Response = &http.Response{}
			assert.False(t, reportRequest(r), "redirect")
			r.Response = nil
			r.Header.Set("X-Gateway-Id", "other")
			assert.False(t, reportRequest(r), "cross-site")
			r.Header.Set("X-Gateway-Id", "gateway-production")
			r.URL.Host = "foreign.invalid"
			assert.False(t, reportRequest(r), "foreign")
		}
	}
}
func TestReportPoolRollover(t *testing.T) {
	for _, h2 := range []bool{true, false} {
		t.Run(map[bool]string{true: "h2", false: "h1"}[h2], func(t *testing.T) {
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			closed := make(chan string, 16)
			var mu sync.Mutex
			seen := map[string]int{}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				id := r.Header.Get("Idempotency-Key")
				mu.Lock()
				seen[id]++
				mu.Unlock()
				assert.Equal(t, id, string(body))
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, h2, r.ProtoMajor == 2)
				w.Header().Set("Peer", r.RemoteAddr)
				io.WriteString(w, "start")
				w.(http.Flusher).Flush()
				if id == "hold" {
					<-resume
				}
				io.WriteString(w, "end")
			}))
			srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
				if s == http.StateClosed {
					closed <- c.RemoteAddr().String()
				}
			}
			srv.EnableHTTP2 = h2
			srv.StartTLS()
			defer srv.Close()
			defer release()
			base := srv.Client().Transport.(*http.Transport)
			now := time.Now()
			p := &reportPool{now: func() time.Time { return now }}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			send := func(id string) *http.Response {
				r, err := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader(id))
				require.NoError(t, err)
				r.Header.Set("Idempotency-Key", id)
				res, err := p.send(base, r)
				require.NoError(t, err)
				return res
			}
			read := func(r *http.Response) string {
				b, e := io.ReadAll(r.Body)
				r.Body.Close()
				require.NoError(t, e)
				require.Equal(t, "startend", string(b))
				return r.Header.Get("Peer")
			}
			old := read(send("warm"))
			hold := send("hold")
			require.Equal(t, old, hold.Header.Get("Peer"))
			now = now.Add(time.Minute)
			fresh := read(send("new"))
			require.NotEqual(t, old, fresh)
			release()
			read(hold)
			select {
			case id := <-closed:
				require.Equal(t, old, id)
			case <-time.After(2 * time.Second):
				require.FailNow(t, "old pool did not drain")
			}
			require.Equal(t, fresh, read(send("next")))
			now = now.Add(time.Minute)
			require.NotEqual(t, fresh, read(send("last")))
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, seen, 5)
			for _, n := range seen {
				assert.Equal(t, 1, n)
			}
		})
	}
}
