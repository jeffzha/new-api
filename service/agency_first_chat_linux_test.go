package service

import (
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/agencyfirstchat"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFirstChatOfferIsScopedAndDoesNotConsumeBody(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "first-chat-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	t.Setenv(agencyfirstchat.DirectoryEnv, dir)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED", "false")
	t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "false")
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "7:8:9")
	const path = "/v1/chat/completions"
	const body = `{"model":"fixture","messages":[]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	defer common.CleanupBodyStorage(c)
	_, err = storage.Seek(4, io.SeekStart)
	require.NoError(t, err)
	id := common.NewRequestId()
	c.Set(common.RequestIdKey, id)
	info := relaycommon.RelayInfo{UserId: 8, TokenId: 9, RequestId: id, RequestURLPath: path, RelayFormat: types.RelayFormatOpenAI, OriginModelName: "fixture", AgencyMoneySeq: 2, FinalPreConsumedQuota: 100, AgencyPaidAllocatedQuota: 100,
		AgencyPricing: &agencycontract.PricingSnapshot{AgencyID: 7, UserID: 8, TokenID: 9, OriginModelName: "fixture", CurrencyCode: "CNY", CommissionEligible: true, FinancialChargeID: id, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: 7, Depth: 1}}}}
	socket := filepath.Join(dir, "first.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	defer l.Close()
	require.NoError(t, os.Chmod(socket, 0600))
	// A client-controlled request ID, retry, mixed funds, other site/identity or
	// query string must not use up the operator's single chance to review.
	for _, alter := range []func(*relaycommon.RelayInfo){
		func(r *relaycommon.RelayInfo) { r.RequestId = common.NewRequestId() },
		func(r *relaycommon.RelayInfo) { r.RetryIndex++ },
		func(r *relaycommon.RelayInfo) { r.AgencyPaidAllocatedQuota-- },
		func(r *relaycommon.RelayInfo) { r.IsPlayground = true },
		func(r *relaycommon.RelayInfo) { r.AgencyMoneySeq++ },
	} {
		copy := info
		alter(&copy)
		offerFirstChat(c, &copy)
	}
	t.Setenv("OPS_GATEWAY_ID", "overseas")
	offerFirstChat(c, &info)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "7:8:10")
	offerFirstChat(c, &info)
	t.Setenv("AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE", "7:8:9")
	c.Request.URL.RawQuery = "test=1"
	offerFirstChat(c, &info)
	c.Request.URL.RawQuery = ""
	require.NoError(t, l.SetDeadline(time.Now().Add(30*time.Millisecond)))
	_, err = l.AcceptUnix()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, l.SetDeadline(time.Now().Add(2*time.Second)))
	done := make(chan struct{})
	go func() { defer close(done); offerFirstChat(c, &info) }()
	conn, err := l.AcceptUnix()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	// No acknowledgement: the request must be released on its own, with no retry.
	wire, err := io.ReadAll(conn)
	require.NoError(t, err)
	<-done
	require.Equal(t, id+model.AgencyComponentKey(body), string(wire))
	pos, err := storage.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.EqualValues(t, 4, pos)
	require.NoError(t, l.SetDeadline(time.Now().Add(30*time.Millisecond)))
	_, err = l.AcceptUnix()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	// A later reservation may use only the exact sequence-specific listener.
	next, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "next-4.sock"), Net: "unix"})
	require.NoError(t, err)
	defer next.Close()
	require.NoError(t, os.Chmod(filepath.Join(dir, "next-4.sock"), 0600))
	require.NoError(t, next.SetDeadline(time.Now().Add(2*time.Second)))
	info.AgencyMoneySeq = 4
	done = make(chan struct{})
	go func() { defer close(done); offerFirstChat(c, &info) }()
	nextConn, err := next.AcceptUnix()
	require.NoError(t, err)
	defer nextConn.Close()
	require.NoError(t, nextConn.SetDeadline(time.Now().Add(2*time.Second)))
	packet := make([]byte, len(wire))
	_, err = io.ReadFull(nextConn, packet)
	require.NoError(t, err)
	require.Equal(t, wire, packet)
	_, err = nextConn.Write([]byte{1})
	require.NoError(t, err)
	<-done
	require.NoError(t, l.SetDeadline(time.Now().Add(30*time.Millisecond)))
	_, err = l.AcceptUnix()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}
