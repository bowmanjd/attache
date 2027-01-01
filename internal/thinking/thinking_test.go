package thinking

import "testing"

func TestNearest(t *testing.T) {
	for _, tc := range []struct {
		level     string
		available []string
		want      string
	}{
		{"high", []string{"off", "high"}, "high"},
		{"medium", []string{"off", "low", "high", "xhigh"}, "low"},
		{"max", []string{"off", "low", "high"}, "high"},
		{"low", []string{"off", "high"}, "high"},
		{"high", []string{"off"}, "off"},
		{"off", []string{"low", "high"}, "low"},
		{"medium", nil, "medium"},
	} {
		if got := Nearest(tc.level, tc.available); got != tc.want {
			t.Errorf("Nearest(%q, %v) = %q, want %q", tc.level, tc.available, got, tc.want)
		}
	}
}
