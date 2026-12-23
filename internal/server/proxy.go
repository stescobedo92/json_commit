package server

import (
	"net"
	"net/http"
	"strings"
)

// proxySet is the list of proxies whose X-Forwarded-For is trusted.
type proxySet struct {
	nets []*net.IPNet
	ips  []net.IP
}

func parseProxies(values []string) *proxySet {
	set := &proxySet{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.Contains(value, "/") {
			_, network, err := net.ParseCIDR(value)
			if err == nil {
				set.nets = append(set.nets, network)
			}
			continue
		}
		if ip := net.ParseIP(value); ip != nil {
			set.ips = append(set.ips, ip)
		}
	}
	if len(set.nets) == 0 && len(set.ips) == 0 {
		return nil
	}
	return set
}

func (p *proxySet) trusts(ip net.IP) bool {
	if p == nil || ip == nil {
		return false
	}
	for _, known := range p.ips {
		if known.Equal(ip) {
			return true
		}
	}
	for _, network := range p.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// clientAddress is the client the rate limit sees. Behind a trusted proxy it
// is the last address in X-Forwarded-For that is not itself a trusted proxy.
func clientAddress(r *http.Request, proxies *proxySet) string {
	host := remoteHost(r)
	ip := net.ParseIP(host)
	if proxies == nil || !proxies.trusts(ip) {
		return host
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(parts[i])
		parsed := net.ParseIP(candidate)
		if parsed == nil {
			continue
		}
		if !proxies.trusts(parsed) {
			return candidate
		}
	}
	return host
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
