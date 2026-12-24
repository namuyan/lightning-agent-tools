package ops

import (
	"path/filepath"
	"testing"
)

func TestOwnerRebalanceShownOnBothChannels(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "ops.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordRebalance(RebalancePart{Ref: "r", TS: 100, From: "11", To: "22", AmountSat: 10_000, CostSat: 27}, OriginOwner); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"11": "（送り元）", "22": "（送り先）"} {
		if a := s.ownerActions(id, 0, 200); len(a) != 1 || a[0].Detail != want {
			t.Errorf("%s: %+v", id, a)
		}
	}
	if a := s.ownerActions("1", 0, 200); len(a) != 0 {
		t.Errorf("prefix must not match: %+v", a)
	}
}
