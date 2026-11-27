package config

import (
	"net/netip"

	"github.com/leeyudok/llmgw/store"
)

// ParseIPPrefixes 는 IP·CIDR 목록(server.trusted_proxies·blocked_ips)을 대역으로 바꾼다.
func ParseIPPrefixes(list []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		p, err := store.ParseCIDR(s)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func parseIPAddr(s string) (netip.Addr, error) {
	return netip.ParseAddr(s)
}
