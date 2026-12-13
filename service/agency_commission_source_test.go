package service

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDomesticCommissionContainerAddressRequiresUniquePrivateInterface(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("172.20.1.5"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("172.21.2.6"), Mask: net.CIDRMask(16, 32)},
	}
	addr, err := domesticSourceAddress("172.20.0.0/16", "18443", addrs)
	require.NoError(t, err)
	require.Equal(t, "172.20.1.5:18443", addr)
	for _, network := range []string{"", "0.0.0.0/0", "172.20.1.1/16", "172.20.0.0/15", "172.22.0.0/16", "127.0.0.0/16", "8.8.0.0/16"} {
		_, err := domesticSourceAddress(network, "18443", addrs)
		require.Error(t, err)
	}
	_, err = domesticSourceAddress("172.20.0.0/16", "0", addrs)
	require.Error(t, err)
	_, err = domesticSourceAddress("172.20.0.0/16", "18443", append(addrs, addrs[0]))
	require.Error(t, err)
}
