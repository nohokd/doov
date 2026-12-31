package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

// Global unicast includes private, shared, documentation and benchmark ranges.
// Limit IPv6 to currently allocated global space, excluding transition ranges.
var specialNetworks = func() []netip.Prefix {
	var ranges []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		ranges = append(ranges, netip.MustParsePrefix(s))
	}
	return ranges
}()

func publicProviderIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" ||
		ip.Is6() && ip.As16()[0]&0xe0 != 0x20 {
		return false
	}
	for _, block := range specialNetworks {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

func providerDial(host string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != host+":443" {
			return nil, errors.New("unexpected provider destination")
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host+".")
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if !publicProviderIP(ip) {
				return nil, errors.New("non-public provider address")
			}
		}
		// Dial the validated literal; net/http still verifies TLS for host.
		d := net.Dialer{Timeout: 5 * time.Second}
		for _, ip := range ips {
			conn, err := d.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, 443).String())
			if err == nil {
				return conn, nil
			}
		}
		return nil, errors.New("provider unreachable")
	}
}
