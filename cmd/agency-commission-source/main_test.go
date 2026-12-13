package main

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sourceEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "127.0.0.1:19443")
	t.Setenv("AGENCY_COMMISSION_SOURCE_CERT_FILE", "/protected/source.pem")
	t.Setenv("AGENCY_COMMISSION_SOURCE_KEY_FILE", "/protected/source-key.pem")
	t.Setenv("AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE", "/protected/ops-ca.pem")
	t.Setenv("AGENCY_COMMAND_LISTEN_ADDRESS", "")
	t.Setenv("SQL_DSN", "postgres://source@127.0.0.1/existing")
}

func TestSourceRequiresCompleteProtectedConfiguration(t *testing.T) {
	for _, name := range []string{
		"OPS_GATEWAY_ID", "AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS",
		"AGENCY_COMMISSION_SOURCE_CERT_FILE", "AGENCY_COMMISSION_SOURCE_KEY_FILE",
		"AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE", "SQL_DSN",
	} {
		t.Run(name, func(t *testing.T) {
			sourceEnvironment(t)
			t.Setenv(name, "")
			// Configuration must fail before any database open or server start.
			require.Nil(t, model.DB)
			require.Error(t, run(context.Background()))
			assert.Nil(t, model.DB)
		})
	}
}

func TestSourceRejectsOtherScopesAndUnsafeListeners(t *testing.T) {
	cases := []struct{ name, value string }{
		{"OPS_GATEWAY_ID", "gateway-overseas"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "0.0.0.0:19443"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "[::]:19443"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "8.8.8.8:19443"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "localhost:19443"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "127.0.0.1:0"},
		{"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", "127.0.0.1:65536"},
		{"AGENCY_COMMAND_LISTEN_ADDRESS", "127.0.0.1:19443"},
		{"AGENCY_COMMISSION_SOURCE_KEY_FILE", " /protected/source-key.pem"},
		{"SQL_DSN", "local"},
		{"SQL_DSN", "clickhouse://127.0.0.1/existing"},
		{"SQL_DSN", "https://127.0.0.1/existing"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.value, func(t *testing.T) {
			sourceEnvironment(t)
			t.Setenv(tc.name, tc.value)
			require.Error(t, validateSourceEnvironment())
		})
	}
}

func TestSourceAcceptsLockingDatabaseAndFixedPrivateListener(t *testing.T) {
	for _, dsn := range []string{"postgres://source@127.0.0.1/existing", "postgresql://source@127.0.0.1/existing", "source@tcp(127.0.0.1:3306)/existing"} {
		for _, address := range []string{"127.0.0.1:19443", "192.168.0.195:19443", "[::1]:19443"} {
			t.Run(dsn+"/"+address, func(t *testing.T) {
				sourceEnvironment(t)
				t.Setenv("SQL_DSN", dsn)
				t.Setenv("AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS", address)
				require.NoError(t, validateSourceEnvironment())
			})
		}
	}
}
