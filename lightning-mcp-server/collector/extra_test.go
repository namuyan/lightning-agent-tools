package collector

import (
	"testing"
	"time"
)

func TestInflightAmounts(t *testing.T) {
	f := newInflight()
	now := time.Now()
	f.add(htlcKey{1, 7}, 50_000, now)
	if f.take(htlcKey{1, 8}) != 0 || f.take(htlcKey{2, 7}) != 0 {
		t.Fatal("other HTLCs must be unknown")
	}
	if f.take(htlcKey{1, 7}) != 50_000 || f.take(htlcKey{1, 7}) != 0 {
		t.Fatal("an amount is returned once")
	}
	for i := 0; i < inflightMax; i++ {
		f.add(htlcKey{3, uint64(i)}, 1, now.Add(-48*time.Hour))
	}
	f.add(htlcKey{4, 1}, 9, now)
	if len(f.m) != 1 || f.take(htlcKey{4, 1}) != 9 {
		t.Fatalf("old entries must be dropped when full: %d", len(f.m))
	}
}
