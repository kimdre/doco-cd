package config

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/kimdre/doco-cd/internal/common/types/set"
)

// ParseTrustedProxyNetworks normalizes a comma-separated list of trusted proxy CIDR ranges.
func ParseTrustedProxyNetworks(value string) ([]netip.Prefix, error) {
	return parseNetworks(value, false)
}

// ParseIPAllowlist accepts individual IP addresses and CIDR ranges.
func ParseIPAllowlist(value string) ([]netip.Prefix, error) {
	return parseNetworks(value, true)
}

func parseNetworks(value string, allowHosts bool) ([]netip.Prefix, error) {
	networks := make([]netip.Prefix, 0)
	seen := set.New[string]()

	for entry := range strings.SplitSeq(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			if !allowHosts {
				return nil, fmt.Errorf("invalid trusted proxy network %q: expected CIDR", entry)
			}

			addr, err := netip.ParseAddr(entry)
			if err != nil || addr.Zone() != "" {
				return nil, fmt.Errorf("invalid network %q: expected IP address or CIDR", entry)
			}

			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		} else if allowHosts && prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}

		normalized := prefix.Masked()

		key := normalized.String()
		if seen.Contains(key) {
			continue
		}

		seen.Add(key)

		networks = append(networks, normalized)
	}

	return networks, nil
}
