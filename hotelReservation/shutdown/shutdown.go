// Package shutdown takes a service out of Consul when its pod is stopped (Dec 7 2026, the replica fixes of
// RESULTS-L 7.19). Before this, a pod's SIGTERM ended the process with its Consul entry left behind: the callers
// kept resolving the dead address and held a reconnecting subchannel to it, and a new pod that got the same IP was
// not a new address to them, so it could wait tens of seconds for its first call.
package shutdown

import (
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
)

// OnTerm runs deregister (the service's Shutdown, which deregisters it from Consul) when the process gets SIGTERM
// or SIGINT, waits HR_DRAIN_MS (default 1000) so the calls already sent on the callers' draining connections can
// finish, then exits 0. HR_DEREGISTER_ON_TERM=0 leaves the signals alone (the process dies on them, as before).
func OnTerm(service string, deregister func()) {
	if os.Getenv("HR_DEREGISTER_ON_TERM") == "0" {
		return
	}
	drain := DrainTime()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-ch
		log.Info().Msgf("%s: %v: deregistering from consul, then draining %v", service, sig, drain)
		deregister()
		time.Sleep(drain)
		os.Exit(0)
	}()
}

// DrainTime is HR_DRAIN_MS as a duration (default 1 s; a bad or negative value gives the default).
func DrainTime() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("HR_DRAIN_MS")); err == nil && v >= 0 {
		return time.Duration(v) * time.Millisecond
	}
	return time.Second
}
