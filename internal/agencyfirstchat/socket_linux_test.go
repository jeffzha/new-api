package agencyfirstchat

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func localPeer(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "first-chat-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv(DirectoryEnv, dir)
	data, err := os.ReadFile("/proc/self/stat")
	require.NoError(t, err)
	ticks := startTicks(string(data))
	require.NotEmpty(t, ticks)
	return fmt.Sprintf("%d:%s", os.Getpid(), ticks)
}

func TestOneReviewPerListener(t *testing.T) {
	peer := localPeer(t)
	digest := strings.Repeat("a", 64)
	charge := strings.Repeat("2", 23) + "ABCabcde12345678"
	for _, tc := range []struct {
		name, producer, hash string
		valid                bool
	}{
		{"different-start", peer + "0", digest, false},
		{"wrong-payload", peer, strings.Repeat("b", 64), false},
		{"two-clients", peer, digest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			results := make(chan error, 2)
			err := Wait(time.Now().Add(3*time.Second), digest, []string{tc.producer}, func() error {
				for range 2 {
					go func() { results <- Offer(charge, tc.hash) }()
				}
				return nil
			}, func(id string) error { require.Equal(t, charge, id); count.Add(1); return nil })
			accepted := 0
			for range 2 {
				if <-results == nil {
					accepted++
				}
			}
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, 1, accepted)
			} else {
				require.Error(t, err)
				require.Zero(t, accepted)
			}
			require.EqualValues(t, accepted, count.Load())
			require.Error(t, Offer(charge, digest))
		})
	}
}

func TestListenerFailureDoesNotReplay(t *testing.T) {
	peer := localPeer(t)
	dir := os.Getenv(DirectoryEnv)
	digest := strings.Repeat("a", 64)
	id := strings.Repeat("1", 39)
	count := 0
	wait := func(ready func() error, delay time.Duration) error {
		return Wait(time.Now().Add(delay), digest, []string{peer}, ready, func(string) error { count++; return nil })
	}
	noop := func() error { return nil }
	require.NoError(t, os.Chmod(dir, 0755))
	require.Error(t, wait(noop, time.Second))
	require.NoError(t, os.Chmod(dir, 0700))
	require.Error(t, wait(noop, 20*time.Millisecond))
	require.Zero(t, count)
	// Disconnect after the entire offer, before the acknowledgement. A missing
	// ACK cannot undo a committed registration or open a second listener.
	require.Error(t, wait(func() error {
		c, err := net.DialTimeout("unix", filepath.Join(dir, "first.sock"), time.Second)
		require.NoError(t, err)
		_, err = c.Write([]byte(id + digest))
		require.NoError(t, err)
		return c.Close()
	}, 2*time.Second))
	require.Equal(t, 1, count)
	require.Error(t, Offer(id, digest))
	require.Equal(t, 1, count)
}

func TestNextReviewBelongsToOneSequence(t *testing.T) {
	peer := localPeer(t)
	digest := strings.Repeat("a", 64)
	id := strings.Repeat("1", 39)
	for _, seq := range []int64{1, 3, 64} {
		_, err := socket(seq)
		require.Error(t, err)
	}
	for _, seq := range []int64{4, 9, 63} {
		result := make(chan error, 1)
		err := WaitAt(seq, time.Now().Add(2*time.Second), digest, []string{peer}, func() error {
			require.Error(t, Offer(id, digest))
			require.Error(t, OfferAt(seq+1, id, digest))
			go func() { result <- OfferAt(seq, id, digest) }()
			return nil
		}, func(charge string) error { require.Equal(t, id, charge); return nil })
		require.NoError(t, err)
		require.NoError(t, <-result)
		require.Error(t, OfferAt(seq, id, digest))
	}
}
