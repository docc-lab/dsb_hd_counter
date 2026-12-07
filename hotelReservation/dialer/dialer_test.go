package dialer

import "testing"

func TestHealthyTarget(t *testing.T) {
	cases := []struct{ env, in, want string }{
		{"", "consul://consul:8500/srv-geo", "consul://consul:8500/srv-geo?healthy=true"},
		{"", "consul://consul:8500/srv-geo?wait=10s", "consul://consul:8500/srv-geo?wait=10s&healthy=true"},
		{"", "consul://consul:8500/srv-geo?healthy=false", "consul://consul:8500/srv-geo?healthy=false"},
		{"", "dns:///geo:8083", "dns:///geo:8083"},
		{"0", "consul://consul:8500/srv-geo", "consul://consul:8500/srv-geo"},
	}
	for _, c := range cases {
		t.Setenv("HR_RESOLVE_HEALTHY", c.env)
		if got := HealthyTarget(c.in); got != c.want {
			t.Errorf("HR_RESOLVE_HEALTHY=%q %s -> %s, want %s", c.env, c.in, got, c.want)
		}
	}
}

func TestReconnectParams(t *testing.T) {
	for _, c := range []struct {
		env string
		on  bool
	}{{"", true}, {"1000", true}, {"250", true}, {"0", false}} {
		t.Setenv("HR_RECONNECT_MAX_MS", c.env)
		if _, ok := ReconnectParams(); ok != c.on {
			t.Errorf("HR_RECONNECT_MAX_MS=%q: option %v, want %v", c.env, ok, c.on)
		}
	}
}
