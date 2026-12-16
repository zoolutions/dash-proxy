package server

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"testing"
)

// BenchmarkDenyRules_Request is the per-request cost of the deny rules file,
// measured where rejectDenied pays it: resolve the client, then look it up for
// the request's host. The client is on no rule, so every lookup runs to the
// end. The list is random IPv4 /16–/24 prefixes, the shape a cloud ASN export
// has.
func BenchmarkDenyRules_Request(b *testing.B) {
	for _, size := range []int{1_000, 20_000} {
		list := benchmarkDenyRulesList(b, size)

		for _, host := range []string{"shop.example", "blog.example"} {
			name := "host_with_rules"
			if host == "blog.example" {
				name = "host_without_rules"
			}

			b.Run(fmt.Sprintf("networks=%d/%s", size, name), func(b *testing.B) {
				req := testRequestFrom("198.18.0.1:44321")
				req.Host = host

				b.ReportAllocs()
				for b.Loop() {
					if list.deniesNetwork(list.clientAddr(req), req.Host) {
						b.Fatal("the benchmark client must not be denied")
					}
				}
			})
		}
	}
}

// BenchmarkDenyRules_LinearScanBaseline is what the same list costs through
// containsAddr, the --deny-ip matcher, for comparison.
func BenchmarkDenyRules_LinearScanBaseline(b *testing.B) {
	for _, size := range []int{1_000, 20_000} {
		prefixes := benchmarkDenyPrefixes(size)
		addr := netip.MustParseAddr("198.18.0.1")

		b.Run(fmt.Sprintf("networks=%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				containsAddr(prefixes, addr)
			}
		})
	}
}

func benchmarkDenyRulesList(b *testing.B, size int) *denyList {
	b.Helper()

	prefixes := benchmarkDenyPrefixes(size)
	networks := make([]string, len(prefixes))
	for i, prefix := range prefixes {
		networks[i] = prefix.String()
	}

	list, err := newDenyList(nil, nil, []DenyRule{
		{Hosts: []string{"shop.example", "www.shop.example"}, Networks: networks},
	}, nil, "")
	if err != nil {
		b.Fatal(err)
	}

	return list
}

// benchmarkDenyPrefixes returns size random IPv4 prefixes of length 16 to 24,
// seeded so every run measures the same list, none covering 198.18.0.0/15
// (the benchmarking range the client comes from).
func benchmarkDenyPrefixes(size int) []netip.Prefix {
	rng := rand.New(rand.NewPCG(161, uint64(size)))
	excluded := netip.MustParsePrefix("198.18.0.0/15")

	prefixes := make([]netip.Prefix, 0, size)
	for len(prefixes) < size {
		addr := netip.AddrFrom4([4]byte{byte(1 + rng.IntN(223)), byte(rng.IntN(256)), byte(rng.IntN(256)), 0})
		prefix := netip.PrefixFrom(addr, 16+rng.IntN(9)).Masked()
		if prefix.Overlaps(excluded) {
			continue
		}
		prefixes = append(prefixes, prefix)
	}

	return prefixes
}
