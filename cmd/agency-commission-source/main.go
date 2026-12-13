// agency-commission-source serves only the domestic product's authoritative
// commission check over its dedicated mTLS listener. It never starts a Gateway
// HTTP server, migrations, collectors or Agency Hub workers.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "commission source takes configuration only from the protected service environment")
		os.Exit(2)
	}
	if err := run(ctx); err != nil {
		// Do not print driver or TLS file errors: their text may contain the
		// protected DSN, file locations or other deployment credentials.
		fmt.Fprintln(os.Stderr, "domestic commission source unavailable; check protected configuration, database and dedicated listener")
		os.Exit(1)
	}
}

func validateSourceEnvironment() error {
	if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" {
		return errors.New("exact domestic product gateway is required")
	}
	for _, name := range []string{
		"AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS",
		"AGENCY_COMMISSION_SOURCE_CERT_FILE",
		"AGENCY_COMMISSION_SOURCE_KEY_FILE",
		"AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE",
		"SQL_DSN",
	} {
		value := os.Getenv(name)
		if value == "" || value != strings.TrimSpace(value) {
			return errors.New("complete explicit source configuration is required")
		}
	}
	address := os.Getenv("AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS")
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("dedicated private listener is required")
	}
	ip := net.ParseIP(host)
	portNumber, portErr := strconv.Atoi(port)
	if ip == nil || ip.IsUnspecified() || !ip.IsLoopback() && !ip.IsPrivate() ||
		portErr != nil || portNumber < 1 || portNumber > 65535 || address == os.Getenv("AGENCY_COMMAND_LISTEN_ADDRESS") {
		return errors.New("dedicated private listener with a fixed port is required")
	}
	dsn := os.Getenv("SQL_DSN")
	if strings.HasPrefix(dsn, "local") || strings.Contains(dsn, "://") &&
		!strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return errors.New("existing PostgreSQL or MySQL locking database is required")
	}
	return nil
}

func run(ctx context.Context) error {
	if err := validateSourceEnvironment(); err != nil {
		return err
	}
	// This opener does not migrate or initialize customer-facing services. Its
	// single-connection pool bounds the source's concurrency and database load.
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	db, err := model.OpenCNIntegrityOperatorDB(startup)
	cancel()
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	if db.Dialector.Name() != "postgres" && db.Dialector.Name() != "mysql" {
		return errors.New("locking source database is required")
	}
	model.DB = db
	defer func() { model.DB = nil }()
	listener, err := service.StartConfiguredDomesticCommissionSource()
	if err != nil {
		return err
	}
	if listener == nil {
		return errors.New("dedicated source listener was not started")
	}
	fmt.Fprintln(os.Stdout, "domestic commission source mTLS listener ready")
	select {
	case <-ctx.Done():
	case err = <-listener.Errors():
		if err == nil {
			err = errors.New("source listener stopped unexpectedly")
		}
	}
	// The source holds a decision for at most five seconds, even if its client
	// disconnects. Let that decision finish before closing the source pool.
	shutdown, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	return errors.Join(err, listener.Shutdown(shutdown))
}
