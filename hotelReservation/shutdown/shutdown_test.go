package shutdown

import (
	"testing"
	"time"
)

func TestDrainTime(t *testing.T) {
	for _, c := range []struct {
		env  string
		want time.Duration
	}{{"", time.Second}, {"250", 250 * time.Millisecond}, {"0", 0}, {"-5", time.Second}, {"x", time.Second}} {
		t.Setenv("HR_DRAIN_MS", c.env)
		if got := DrainTime(); got != c.want {
			t.Errorf("HR_DRAIN_MS=%q: %v, want %v", c.env, got, c.want)
		}
	}
}
