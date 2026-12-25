package opsclient

import (
	"context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

func TestStationActivationAndRotation(t *testing.T) {
	t.Setenv("OPS_STATION_DIR", t.TempDir())
	t.Setenv("CRYPTO_SECRET", "test-symmetric-encryption-key-32-bytes")
	t.Setenv("OPS_PUSH_URL", "")
	t.Setenv("OPS_PUSH_KEY_ID", "")
	t.Setenv("OPS_PUSH_SECRET", "")
	t.Cleanup(func() { activeStation.Store(nil) })
	s := Station{URL: "https://ops.example.org", Gateway: "test-one", Secret: "only-for-local-integration-tests", Revision: "environment"}
	ctx := t.Context()
	ok := func(context.Context, Station) error { return nil }
	for _, bad := range []string{"http://ops.example.org", "HTTPS://ops.example.org", "https://ops.example.org/api/v1/ingest/v1/usage-events", "https://other@ops.example.org", "https://ops.example.org?token=1"} {
		v := s
		v.URL = bad
		require.ErrorIs(t, SaveStation(ctx, v, ok), ErrStationInvalid)
	}
	require.NoFileExists(t, stationPath())
	require.NoError(t, SaveStation(ctx, s, ok))
	blob, err := os.ReadFile(stationPath())
	require.NoError(t, err)
	assert.NotContains(t, string(blob), s.Secret)
	require.ErrorIs(t, SaveStation(ctx, s, ok), ErrStationConflict)
	activeStation.Store(nil)
	require.NoError(t, RefreshStation())
	old := CurrentStation()
	assert.Equal(t, old.Secret, old.ReceiptBindingSecret())
	assert.Equal(t, "independent", SigningSecret(old.URL, old.Gateway, "independent"))
	require.Equal(t, s.Secret, old.Secret)
	t.Setenv("OPS_PUSH_URL", s.URL)
	t.Setenv("OPS_PUSH_KEY_ID", s.Gateway)
	t.Setenv("OPS_PUSH_SECRET", s.Secret)
	edit := old
	edit.Secret = ""
	edit.ConsoleURL = "https://user@console.example.org"
	require.ErrorIs(t, SaveStation(ctx, edit, ok), ErrStationInvalid)
	edit.ConsoleURL = "https://console.example.org:8443"
	require.NoError(t, SaveStation(ctx, edit, func(_ context.Context, proposed Station) error {
		require.Equal(t, old.URL, proposed.URL)
		require.Equal(t, old.Secret, proposed.Secret)
		return nil
	}))
	activeStation.Store(nil)
	require.NoError(t, RefreshStation())
	old = CurrentStation()
	require.Equal(t, edit.ConsoleURL, old.ConsoleURL)
	require.Equal(t, s.Secret, old.Secret)
	changed := old
	changed.Gateway = "other"
	require.ErrorIs(t, SaveStation(ctx, changed, ok), ErrStationConflict)
	changed = old
	changed.Secret = "second-local-integration-secret"
	require.ErrorIs(t, SaveStation(ctx, changed, func(context.Context, Station) error { return ErrStationCheck }), ErrStationCheck)
	require.Equal(t, old, CurrentStation())
	require.NoError(t, SaveStation(ctx, changed, ok))
	assert.Equal(t, changed.Secret, SigningSecret(old.URL, old.Gateway, old.Secret))
	assert.Equal(t, old.Secret, SigningSecret("https://other.example.org", old.Gateway, old.Secret))
	assert.Equal(t, "independent", SigningSecret(old.URL, old.Gateway, "independent"))
	activeStation.Store(nil)
	require.NoError(t, RefreshStation())
	third := CurrentStation()
	third.Secret = "third-secret-after-restart"
	require.NoError(t, SaveStation(ctx, third, ok))
	assert.Equal(t, third.Secret, StationSecret(old.URL, old.Gateway, changed.Secret))
	assert.Equal(t, third.Secret, SigningSecret(old.URL, old.Gateway, old.Secret))
	t.Setenv("CRYPTO_SECRET", "wrong-symmetric-encryption-key-32-bytes")
	require.ErrorIs(t, RefreshStation(), ErrStationStorage)
	assert.Equal(t, third.Secret, CurrentStation().Secret)
}
