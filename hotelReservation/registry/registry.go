package registry

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	consul "github.com/hashicorp/consul/api"
	"github.com/rs/zerolog/log"
)

// NewClient returns a new Client with connection to consul
func NewClient(addr string) (*Client, error) {
	cfg := consul.DefaultConfig()
	cfg.Address = addr

	var c *consul.Client
	var err error

	// Retry connection to Consul with backoff
	for i := 0; i < 5; i++ {
		c, err = consul.NewClient(cfg)
		if err == nil {
			// Test the connection
			_, err = c.Status().Leader()
			if err == nil {
				log.Info().Msgf("Successfully connected to Consul at %s", addr)
				return &Client{c}, nil
			}
		}

		log.Error().Msgf("Failed to connect to Consul (attempt %d/5): %v", i+1, err)
		if i < 4 {
			time.Sleep(time.Duration(i+1) * 2 * time.Second)
		}
	}

	return nil, fmt.Errorf("failed to connect to Consul after 5 attempts: %v", err)
}

// Client provides an interface for communicating with registry
type Client struct {
	*consul.Client
}

// Look for the network device being dedicated for gRPC traffic.
// The network CDIR should be specified in os environment
// "DSB_HOTELRESERV_GRPC_NETWORK".
// If not found, return the first non loopback IP address.
func getLocalIP() (string, error) {
	var ipGrpc string
	var ips []net.IP

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				ips = append(ips, ipnet.IP)
			}
		}
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("registry: can not find local ip")
	} else if len(ips) > 1 {
		// by default, return the first network IP address found.
		ipGrpc = ips[0].String()

		grpcNet := os.Getenv("DSB_GRPC_NETWORK")
		_, ipNetGrpc, err := net.ParseCIDR(grpcNet)
		if err != nil {
			log.Error().Msgf("An invalid network CIDR is set in environment DSB_HOTELRESERV_GRPC_NETWORK: %v", grpcNet)
		} else {
			for _, ip := range ips {
				if ipNetGrpc.Contains(ip) {
					ipGrpc = ip.String()
					log.Info().Msgf("gRPC traffic is routed to the dedicated network %s", ipGrpc)
					break
				}
			}
		}
	} else {
		// only one network device existed
		ipGrpc = ips[0].String()
	}

	return ipGrpc, nil
}

// Register a service with registry
func (c *Client) Register(name string, id string, ip string, port int) error {
	if ip == "" {
		var err error
		ip, err = getLocalIP()
		if err != nil {
			return err
		}
	}

	reg := &consul.AgentServiceRegistration{
		ID:      id,
		Name:    name,
		Port:    port,
		Address: ip,
		Check:   TCPCheck(id, name, ip, port),
	}

	log.Info().Msgf("Trying to register service [ name: %s, id: %s, address: %s:%d ]", name, id, ip, port)

	// Retry registration with backoff
	for i := 0; i < 3; i++ {
		err := c.Agent().ServiceRegister(reg)
		if err == nil {
			log.Info().Msgf("Successfully registered service [ name: %s, id: %s ]", name, id)
			return nil
		}
		log.Error().Msgf("Failed to register service (attempt %d/3): %v", i+1, err)
		if i < 2 {
			time.Sleep(time.Duration(i+1) * time.Second)
		}
	}

	return fmt.Errorf("failed to register service after 3 attempts")
}

// Deregister removes the service address from registry
func (c *Client) Deregister(id string) error {
	return c.Agent().ServiceDeregister(id)
}

// TCPCheck is the health check every instance registers with (Dec 7 2026, the replica fixes of RESULTS-L 7.19): a
// TCP connect to the instance's own port every HR_CONSUL_CHECK_INTERVAL (1s), critical after
// HR_CONSUL_CHECK_FAILURES (2) failed connects, and removed by Consul after HR_CONSUL_DEREG_AFTER (1m, Consul's
// minimum) critical. The callers resolve passing instances only (dialer.Dial), so a dead pod's address leaves their
// lists within a few seconds even when the pod was killed without its SIGTERM deregistration. The kernel answers
// the connect from the listen queue, so a CPU-throttled instance still passes. The registrations of the earlier
// images had no check (they had been dropped for "network connectivity issues"); HR_CONSUL_CHECK=off restores that.
func TCPCheck(id, name, ip string, port int) *consul.AgentServiceCheck {
	if os.Getenv("HR_CONSUL_CHECK") == "off" {
		return nil
	}
	return &consul.AgentServiceCheck{
		CheckID: "tcp-" + id,
		Name:    name + " tcp",
		TCP:     net.JoinHostPort(ip, strconv.Itoa(port)),
		// passing from the registration: the services register after their listener is open, and the callers resolve
		// passing instances only, so a new pod is reachable at once instead of after the check's first run (a new
		// check starts critical by default; the Dec 7 live check saw the first call ~1 s later for it)
		Status:                         consul.HealthPassing,
		Interval:                       envOr("HR_CONSUL_CHECK_INTERVAL", "1s"),
		Timeout:                        envOr("HR_CONSUL_CHECK_TIMEOUT", "1s"),
		FailuresBeforeCritical:         envIntOr("HR_CONSUL_CHECK_FAILURES", 2),
		DeregisterCriticalServiceAfter: envOr("HR_CONSUL_DEREG_AFTER", "1m"),
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envIntOr(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v >= 0 {
		return v
	}
	return def
}
