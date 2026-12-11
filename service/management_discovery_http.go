package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// ManagementDiscoveryHTTPClient is for URLs supplied to management previews.
// It never inherits relay proxies, private address exceptions, or TLS options.
var ManagementDiscoveryHTTPClient = newManagementDiscoveryHTTPClient(net.DefaultResolver, (&net.Dialer{Timeout: 5 * time.Second}).DialContext)

type managementDiscoveryTransport struct{ *http.Transport }

func newManagementDiscoveryHTTPClient(resolver ssrfResolver, dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	policy := &common.SSRFProtection{AllowedPorts: []int{443, 8443, 9000}, ApplyIPFilterForDomain: true}
	globalIPv6 := netip.MustParsePrefix("2000::/3")
	transitionIPv6 := netip.MustParsePrefix("2002::/16")
	discoveryDialer := &protectedFetchDialer{
		resolver:      resolver,
		getProtection: func() (*common.SSRFProtection, bool, error) { return policy, true, nil },
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() ||
				(ip.Is6() && (!globalIPv6.Contains(ip) || transitionIPv6.Contains(ip))) ||
				ip == netip.AddrFrom4([4]byte{168, 63, 129, 16}) { // Azure platform services
				return nil, errors.New("management discovery destination is not public")
			}
			return dial(ctx, network, address)
		},
	}
	return &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: managementDiscoveryTransport{&http.Transport{
			DialContext:            discoveryDialer.DialContext,
			DisableKeepAlives:      true,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  10 * time.Second,
			MaxResponseHeaderBytes: 32 << 10,
		}},
	}
}

func (t managementDiscoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Hostname() == "" ||
		req.URL.User != nil || req.URL.Opaque != "" || req.URL.Fragment != "" ||
		(req.Host != "" && req.Host != req.URL.Host) {
		return nil, errors.New("management discovery requires a direct HTTPS GET")
	}
	resp, err := t.Transport.RoundTrip(req)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 2<<20)
	}
	return resp, err
}
