package ops

import (
	"strings"
	"testing"
)

func TestStandby(t *testing.T) {
	for _, c := range []struct {
		local, in, out int64
		days, cands    int
		label          HealthLabel
		ja, en         string
	}{
		{2_378_919, 0, 5, 0, 0, HealthWatch, "条件に当たらない（自分側 23.8%", "23.8%"},
		{7_986_687, 0, 0, 0, 0, HealthHealthy, "条件に当たらない（自分側 79.9%", "needs"},
		{1_500_000, 0, 5, 3, 0, HealthHealthy, "20% 以下が 3 日目、7日で補充", "3 of the 7 days"},
		{8_500_000, 0, 5, 9, 0, HealthWatch, "直近30日に入ってくる流れがない", "no inflow"},
		{1_500_000, 5, 0, 9, 0, HealthWatch, "直近30日に売れた実績がない", "no sales"},
		{1_500_000, 0, 5, 9, 0, HealthWatch, "条件には当たるが候補なし", "no source"},
		{1_500_000, 0, 5, 9, 2, HealthWatch, "今日の候補が 2 件", "2 paid"},
		{1_500_000, 0, 5, 9, 0, HealthCritical, "重大", "critical"},
	} {
		m := ChannelMetrics{CapacitySat: 10_000_000, LocalSat: c.local, Flow30dInSat: c.in, Flow30dOutSat: c.out, DaysOutsideMild: c.days}
		if ja, en := Standby(m, c.label, c.cands); !strings.Contains(ja, c.ja) || !strings.Contains(en, c.en) {
			t.Errorf("%+v:\n%s\n%s", c, ja, en)
		}
	}
}
