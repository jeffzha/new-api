package agencyhub

import (
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port                         string
	BasePath                     string
	PublicBaseURL                string
	PlatformBaseURL              string
	BrowserOrigin                string
	CookieName                   string
	CookieSecure                 bool
	SessionIdle                  time.Duration
	SessionAbsolute              time.Duration
	LoginLockout                 time.Duration
	MaxLoginAttempts             int
	MinSpreadBPS                 int
	SalesCapBPS                  int
	FactProjectionEnabled        bool
	CommissionEnabled            bool
	WithdrawalsEnabled           bool
	AutoMigrate                  bool
	InstanceID                   string
	SSOPublicKeyFile             string
	CommandServicePublicKeyFile  string
	CommandServicePrivateKeyFile string
	DeliveryKeyFile              string
	CommandRequireTLS            bool
	CommandGatewayURL            string
	CommandClientCAFile          string
	CommandClientCertFile        string
	CommandClientKeyFile         string
	CommandServerName            string
	CommandAllowLocalSQLite      bool
	ExportDir                    string
	CursorSecret                 string
	ReconcileInterval            time.Duration
	// Only set by the domestic first-handoff command, never by LoadConfig.
	KeepSelectedConsumer bool
}

func LoadConfig() Config {
	instance := strings.TrimSpace(os.Getenv("AGENCY_HUB_INSTANCE_ID"))
	if instance == "" {
		host, _ := os.Hostname()
		instance = host + "-" + strconv.Itoa(os.Getpid())
	}
	return Config{
		Port:                         envString("AGENCY_HUB_PORT", "3201"),
		BasePath:                     normalizeBasePath(envString("AGENCY_HUB_BASE_PATH", "/agency")),
		PublicBaseURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("AGENCY_HUB_PUBLIC_BASE_URL")), "/"),
		PlatformBaseURL:              strings.TrimRight(strings.TrimSpace(os.Getenv("AGENCY_HUB_PLATFORM_BASE_URL")), "/"),
		BrowserOrigin:                strings.TrimRight(strings.TrimSpace(os.Getenv("AGENCY_HUB_BROWSER_ORIGIN")), "/"),
		CookieName:                   envString("AGENCY_HUB_COOKIE_NAME", "agency_session"),
		CookieSecure:                 envBool("AGENCY_HUB_COOKIE_SECURE", true),
		SessionIdle:                  envDuration("AGENCY_HUB_SESSION_IDLE_SECONDS", 1800),
		SessionAbsolute:              envDuration("AGENCY_HUB_SESSION_ABSOLUTE_SECONDS", 28800),
		LoginLockout:                 envDuration("AGENCY_HUB_LOGIN_LOCKOUT_SECONDS", 900),
		MaxLoginAttempts:             envInt("AGENCY_HUB_MAX_LOGIN_ATTEMPTS", 5),
		MinSpreadBPS:                 envInt("AGENCY_HUB_MIN_SPREAD_BPS", 0),
		SalesCapBPS:                  envInt("AGENCY_HUB_SALES_CAP_BPS", 30000),
		FactProjectionEnabled:        envBoolAny(true, "AGENCY_HUB_FACT_PROJECTION_ENABLED", "AGENCY_FACT_PROJECTION_ENABLED"),
		CommissionEnabled:            envBoolAny(false, "AGENCY_HUB_COMMISSION_PROCESSING_ENABLED", "AGENCY_COMMISSION_PROCESSING_ENABLED"),
		WithdrawalsEnabled:           envBoolAny(false, "AGENCY_HUB_WITHDRAWALS_ENABLED", "AGENCY_WITHDRAWALS_ENABLED"),
		AutoMigrate:                  envBool("AGENCY_HUB_AUTO_MIGRATE", false),
		InstanceID:                   instance,
		SSOPublicKeyFile:             strings.TrimSpace(os.Getenv("AGENCY_HUB_SSO_PUBLIC_KEY_FILE")),
		CommandServicePublicKeyFile:  strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_SERVICE_PUBLIC_KEY_FILE")),
		CommandServicePrivateKeyFile: strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_SERVICE_PRIVATE_KEY_FILE")),
		DeliveryKeyFile:              strings.TrimSpace(os.Getenv("AGENCY_HUB_DELIVERY_KEY_FILE")),
		CommandRequireTLS:            envBool("AGENCY_HUB_COMMAND_REQUIRE_TLS", true),
		CommandGatewayURL:            strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_GATEWAY_URL")),
		CommandClientCAFile:          strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_CA_FILE")),
		CommandClientCertFile:        strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_CLIENT_CERT_FILE")),
		CommandClientKeyFile:         strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_CLIENT_KEY_FILE")),
		CommandServerName:            strings.TrimSpace(os.Getenv("AGENCY_HUB_COMMAND_SERVER_NAME")),
		CommandAllowLocalSQLite:      envBool("AGENCY_HUB_COMMAND_ALLOW_LOCAL_SQLITE", false),
		ExportDir:                    strings.TrimSpace(os.Getenv("AGENCY_HUB_EXPORT_DIR")),
		CursorSecret:                 strings.TrimSpace(os.Getenv("AGENCY_HUB_CURSOR_SECRET")),
		ReconcileInterval:            envDuration("AGENCY_HUB_RECONCILE_INTERVAL_SECONDS", 300),
	}
}

func normalizeBasePath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "/agency"
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	value = strings.TrimRight(value, "/")
	if value == "" {
		return "/agency"
	}
	return value
}
func envString(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}
func envInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value == 0 {
		return fallback
	}
	return value
}
func envBool(name string, fallback bool) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(name)))
	if err != nil {
		return fallback
	}
	return value
}

func envBoolAny(fallback bool, names ...string) bool {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			if parsed, err := strconv.ParseBool(value); err == nil {
				return parsed
			}
		}
	}
	return fallback
}
func envDuration(name string, fallback int) time.Duration {
	return time.Duration(envInt(name, fallback)) * time.Second
}
