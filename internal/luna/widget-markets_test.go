package luna

import "testing"

func TestMarketChangeText(t *testing.T) {
	cases := []struct {
		change float64
		text   string
		dir    int
		big    bool
	}{
		{0, "0.00", 0, false},
		{-0.004, "0.00", 0, false},
		{0.004, "0.00", 0, false},
		{0.005, "+0.01", 1, false},
		{1.234, "+1.23", 1, false},
		{-1.999, "-2.00", -1, true},
		{2, "+2.00", 1, true},
		{-3.5, "-3.50", -1, true},
	}
	for _, c := range cases {
		m := market{PercentChange: c.change}
		if got := m.ChangeText(); got != c.text {
			t.Errorf("ChangeText(%v) = %q, want %q", c.change, got, c.text)
		}
		if got := m.ChangeDirection(); got != c.dir {
			t.Errorf("ChangeDirection(%v) = %d, want %d", c.change, got, c.dir)
		}
		if got := m.IsBigMove(); got != c.big {
			t.Errorf("IsBigMove(%v) = %v, want %v", c.change, got, c.big)
		}
	}
}
