package dialer

import (
	"github.com/docc-lab/dsb_hd_counter/hotelReservation/gordion"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/docc-lab/dsb_hd_counter/hotelReservation/interceptor"
	"github.com/docc-lab/dsb_hd_counter/hotelReservation/tls"
	"github.com/grpc-ecosystem/grpc-opentracing/go/otgrpc"
	consul "github.com/hashicorp/consul/api"
	opentracing "github.com/opentracing/opentracing-go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
)

// DialOption allows optional config for dialer
type DialOption func(name string) (grpc.DialOption, error)

// WithTracer traces rpc calls
func WithTracer(tracer opentracing.Tracer) DialOption {
	return func(name string) (grpc.DialOption, error) {
		return grpc.WithUnaryInterceptor(otgrpc.OpenTracingClientInterceptor(tracer)), nil
	}
}

// WithBalancer enables client side load balancing
func WithBalancer(registry *consul.Client) DialOption {
	return func(name string) (grpc.DialOption, error) {
		return grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"round_robin":{}}]}`), nil
	}
}

// WithTiming adds timing interceptor to client connections
func WithTiming() DialOption {
	return func(name string) (grpc.DialOption, error) {
		return grpc.WithUnaryInterceptor(interceptor.TimingClientInterceptor()), nil
	}
}

// WithTracerAndTiming combines tracing and timing interceptors
func WithTracerAndTiming(tracer opentracing.Tracer) DialOption {
	return func(name string) (grpc.DialOption, error) {
		return grpc.WithUnaryInterceptor(
			interceptor.ChainUnaryClientInterceptors(
				otgrpc.OpenTracingClientInterceptor(tracer),
				interceptor.TimingClientInterceptor(),
			),
		), nil
	}
}

// Dial returns a load balanced grpc client conn with tracing interceptor
func Dial(name string, opts ...DialOption) (*grpc.ClientConn, error) {

	dialopts := []grpc.DialOption{
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             120 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	if tlsopt := tls.GetDialOpt(); tlsopt != nil {
		dialopts = append(dialopts, tlsopt)
	} else {
		dialopts = append(dialopts, grpc.WithInsecure())
	}

	for _, fn := range opts {
		opt, err := fn(name)
		if err != nil {
			return nil, fmt.Errorf("config error: %v", err)
		}
		dialopts = append(dialopts, opt)
	}

	// per-endpoint dictionary: caller send stamp, blocked-time accounting and the
	// caller-side view of every callee endpoint (pass-through when not configured)
	dialopts = append(dialopts, grpc.WithChainUnaryInterceptor(gordion.ClientInterceptor()))
	if opt, ok := ReconnectParams(); ok {
		dialopts = append(dialopts, opt)
	}
	name = HealthyTarget(name)

	conn, err := grpc.Dial(name, dialopts...)
	if err != nil {
		return nil, fmt.Errorf("failed to dial %s: %v", name, err)
	}

	return conn, nil
}

// HealthyTarget asks the Consul resolver for passing instances only (Dec 7 2026, the replica fixes of
// RESULTS-L 7.19): the registrations carry a TCP check (registry.TCPCheck), so a dead pod's address leaves the
// list, its reconnecting subchannel goes with it, and a new pod that reuses the address is a new address that is
// connected at once. HR_RESOLVE_HEALTHY=0 resolves every registered instance, as before.
func HealthyTarget(name string) string {
	if os.Getenv("HR_RESOLVE_HEALTHY") == "0" || !strings.HasPrefix(name, "consul://") || strings.Contains(name, "healthy=") {
		return name
	}
	if strings.Contains(name, "?") {
		return name + "&healthy=true"
	}
	return name + "?healthy=true"
}

// ReconnectParams bounds the delay before a failed subchannel reconnects at HR_RECONNECT_MAX_MS (default 1000):
// 100 ms first, x1.6 per failure, jitter 0.2, at most the cap, instead of gRPC's default (1 s, x1.6, up to 120 s),
// so an address that comes back is used within about a second (Dec 7 2026, RESULTS-L 7.19). The connect
// deadline stays gRPC's default (20 s) so a CPU-throttled callee can still finish its handshake.
// HR_RECONNECT_MAX_MS=0 keeps gRPC's default backoff (ok = false).
func ReconnectParams() (grpc.DialOption, bool) {
	maxMs := 1000
	if v, err := strconv.Atoi(os.Getenv("HR_RECONNECT_MAX_MS")); err == nil {
		maxMs = v
	}
	if maxMs <= 0 {
		return nil, false
	}
	max := time.Duration(maxMs) * time.Millisecond
	base := 100 * time.Millisecond
	if base > max {
		base = max
	}
	return grpc.WithConnectParams(grpc.ConnectParams{
		Backoff:           backoff.Config{BaseDelay: base, Multiplier: 1.6, Jitter: 0.2, MaxDelay: max},
		MinConnectTimeout: 20 * time.Second,
	}), true
}
