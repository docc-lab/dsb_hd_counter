package registry

import "testing"

func TestTCPCheck(t *testing.T) {
	c := TCPCheck("u-1", "srv-geo", "10.0.0.7", 8083)
	if c == nil || c.TCP != "10.0.0.7:8083" || c.CheckID != "tcp-u-1" || c.Interval != "1s" || c.Timeout != "1s" ||
		c.FailuresBeforeCritical != 2 || c.DeregisterCriticalServiceAfter != "1m" || c.Status != "passing" {
		t.Fatalf("default check %+v", c)
	}
	t.Setenv("HR_CONSUL_CHECK_INTERVAL", "2s")
	t.Setenv("HR_CONSUL_CHECK_FAILURES", "3")
	if c := TCPCheck("u-1", "srv-geo", "10.0.0.7", 8083); c.Interval != "2s" || c.FailuresBeforeCritical != 3 {
		t.Fatalf("env overrides %+v", c)
	}
	t.Setenv("HR_CONSUL_CHECK", "off")
	if c := TCPCheck("u-1", "srv-geo", "10.0.0.7", 8083); c != nil {
		t.Fatalf("HR_CONSUL_CHECK=off: %+v", c)
	}
}
