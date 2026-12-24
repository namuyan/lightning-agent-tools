package collector

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
)

func TestDisabledAlert(t *testing.T) {
	dir := t.TempDir()
	s, err := ops.Open(filepath.Join(dir, "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	c := &Collector{Store: s, Queue: &ops.Queue{StateDir: dir}, Now: func() time.Time { return now }}
	step := func(after time.Duration, active, disabled bool, want int) {
		t.Helper()
		now = now.Add(after)
		c.checkDisabled(&lnrpc.Channel{ChanId: 7, Active: active, PeerAlias: "p", ChannelPoint: "ab:0"}, "local",
			&lnrpc.RoutingPolicy{Disabled: disabled})
		f, _ := filepath.Glob(filepath.Join(dir, "alerts", "*.json"))
		if len(f) != want {
			t.Fatalf("%d alerts, want %d", len(f), want)
		}
	}
	const m = time.Minute
	step(0, true, true, 0)
	step(10*m, true, true, 0)
	step(10*m, true, false, 0) // lnd fixed it itself: no message
	step(10*m, true, true, 0)
	step(10*m, false, true, 0) // peer offline: the clock starts again
	step(10*m, true, true, 0)
	step(20*m, true, true, 0)
	step(3*time.Hour, true, true, 0) // collect was down: starts again
	step(20*m, true, true, 0)
	step(10*m, true, true, 1)
	step(10*m, true, true, 1)
	step(10*m, false, true, 1)
	step(10*m, true, true, 1)
	step(10*m, true, false, 2) // back
	step(10*m, true, false, 2)
}

func TestLinkFailReason(t *testing.T) {
	for want, e := range map[string]*routerrpc.LinkFailEvent{
		"INSUFFICIENT_BALANCE": {FailureDetail: routerrpc.FailureDetail_INSUFFICIENT_BALANCE, WireFailure: lnrpc.Failure_TEMPORARY_CHANNEL_FAILURE},
		"FEE_INSUFFICIENT":     {FailureDetail: routerrpc.FailureDetail_NO_DETAIL, WireFailure: lnrpc.Failure_FEE_INSUFFICIENT},
		"NO_DETAIL":            {FailureDetail: routerrpc.FailureDetail_NO_DETAIL},
	} {
		if got := linkFailReason(e); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
