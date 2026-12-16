package server

import (
	"math/rand/v2"
	"net/netip"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func testNetworkSet(t testing.TB, entries ...string) *networkSet {
	t.Helper()

	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		prefixes = append(prefixes, netip.MustParsePrefix(entry))
	}

	return newNetworkSet(prefixes)
}

func TestNetworkSet_Contains(t *testing.T) {
	set := testNetworkSet(t,
		"203.0.113.0/24", "198.51.100.7/32", "10.0.0.0/8",
		"2001:db8:1::/48", "2001:db8:ffff::1/128",
	)

	tests := []struct {
		name     string
		addr     string
		expected bool
	}{
		{"inside an IPv4 range", "203.0.113.9", true},
		{"first address of an IPv4 range", "203.0.113.0", true},
		{"last address of an IPv4 range", "203.0.113.255", true},
		{"just past an IPv4 range", "203.0.114.0", false},
		{"just before an IPv4 range", "203.0.112.255", false},
		{"an exact IPv4 address", "198.51.100.7", true},
		{"next to an exact IPv4 address", "198.51.100.8", false},
		{"IPv4-mapped IPv6 is unmapped first", "::ffff:203.0.113.9", true},
		{"inside an IPv6 range", "2001:db8:1:2::9", true},
		{"outside an IPv6 range", "2001:db8:2::1", false},
		{"an exact IPv6 address", "2001:db8:ffff::1", true},
		{"a zone is ignored", "2001:db8:1::5%eth0", true},
		{"an IPv4 address never matches an IPv6 range", "32.1.13.184", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, set.contains(netip.MustParseAddr(tt.addr)))
		})
	}
}

func TestNetworkSet_ZeroAddrMatchesNothing(t *testing.T) {
	assert.False(t, testNetworkSet(t, "0.0.0.0/1", "::/1").contains(netip.Addr{}))
}

func TestNetworkSet_NilAndEmptyMatchNothing(t *testing.T) {
	var set *networkSet
	assert.False(t, set.contains(netip.MustParseAddr("203.0.113.9")))
	assert.False(t, newNetworkSet(nil).contains(netip.MustParseAddr("203.0.113.9")))
}

// The deny rules refuse a default route before it gets here, but the set
// itself must still compute the whole family's range without overflowing.
func TestNetworkSet_DefaultRoutesCoverTheirFamily(t *testing.T) {
	set := testNetworkSet(t, "0.0.0.0/0", "::/0")

	assert.True(t, set.contains(netip.MustParseAddr("255.255.255.255")))
	assert.True(t, set.contains(netip.MustParseAddr("::")))
	assert.True(t, set.contains(netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff")))
}

func TestNetworkSet_MergesOverlappingAndAdjacentRanges(t *testing.T) {
	set := testNetworkSet(t,
		"10.0.1.0/24", "10.0.0.0/24", // adjacent, out of order
		"10.0.0.128/25", // inside the first
		"192.168.0.0/16", "192.168.4.0/24",
		"2001:db8::/33", "2001:db8:8000::/33", // adjacent halves of a /32
	)

	assert.Equal(t, []ipv4Range{
		{lo: 0x0a000000, hi: 0x0a0001ff},
		{lo: 0xc0a80000, hi: 0xc0a8ffff},
	}, set.v4)
	assert.Len(t, set.v6, 1)
}

// A set lives as long as its deployment, so the merge must not keep the
// pre-merge ranges alive: 100 sets of 99,000 adjacent addresses that each
// fold into one range hold about 80 MB (IPv4) or 320 MB (IPv6) if it does.
func TestNetworkSet_MergedSetsDoNotRetainTheirInput(t *testing.T) {
	tests := []struct {
		name string
		addr func(j int) netip.Addr
	}{
		{"IPv4", func(j int) netip.Addr {
			return netip.AddrFrom4([4]byte{10, byte(j >> 16), byte(j >> 8), byte(j)})
		}},
		{"IPv6", func(j int) netip.Addr {
			return netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 13: byte(j >> 16), 14: byte(j >> 8), 15: byte(j)})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adjacent := make([]netip.Prefix, 99_000)
			for j := range adjacent {
				addr := tt.addr(j)
				adjacent[j] = netip.PrefixFrom(addr, addr.BitLen())
			}

			before := testHeapInUse()
			sets := make([]*networkSet, 100)
			for i := range sets {
				sets[i] = newNetworkSet(adjacent)
			}
			retained := testHeapInUse() - before

			assert.Equal(t, 1, len(sets[0].v4)+len(sets[0].v6))
			assert.Less(t, retained, int64(8<<20), "retained %d MB", retained>>20)
			runtime.KeepAlive(sets)
		})
	}
}

func TestNetworkSet_TopOfTheAddressSpaceDoesNotOverflow(t *testing.T) {
	set := testNetworkSet(t,
		"255.255.255.255/32", "255.255.255.0/24", "255.255.255.254/32",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128", "ffff:ffff:ffff:ffff::/64", "ffff::/16",
	)

	assert.Len(t, set.v4, 1)
	assert.Len(t, set.v6, 1)
	assert.True(t, set.contains(netip.MustParseAddr("255.255.255.255")))
	assert.True(t, set.contains(netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff")))
	assert.False(t, set.contains(netip.MustParseAddr("255.255.254.255")))
	assert.False(t, set.contains(netip.MustParseAddr("fffe:ffff::1")))
}

// The binary search must agree with the linear scan it replaces, for both
// families and for every prefix length, including ranges that merge.
func TestNetworkSet_AgreesWithPrefixContains(t *testing.T) {
	rng := rand.New(rand.NewPCG(161, 2026))

	for round := range 50 {
		prefixes := make([]netip.Prefix, 0, 200)
		for range 100 {
			prefixes = append(prefixes, testRandomPrefix(rng, true), testRandomPrefix(rng, false))
		}

		set := newNetworkSet(prefixes)

		for range 2000 {
			var addr netip.Addr
			if rng.IntN(2) == 0 {
				addr = testRandomAddr(rng, true)
			} else {
				// Near a known prefix, so the boundaries get exercised.
				addr = prefixes[rng.IntN(len(prefixes))].Addr()
			}

			expected := containsAddr(prefixes, addr)
			if got := set.contains(addr); got != expected {
				t.Fatalf("round %d: contains(%s) = %v, linear scan says %v", round, addr, got, expected)
			}
		}

		for range 2000 {
			addr := testRandomAddr(rng, false)
			if got, expected := set.contains(addr), containsAddr(prefixes, addr); got != expected {
				t.Fatalf("round %d: contains(%s) = %v, linear scan says %v", round, addr, got, expected)
			}
		}
	}
}

func testRandomAddr(rng *rand.Rand, v4 bool) netip.Addr {
	if v4 {
		var b [4]byte
		for i := range b {
			// A narrow alphabet so random addresses often land in random prefixes.
			b[i] = byte(rng.IntN(4))
		}
		return netip.AddrFrom4(b)
	}

	var b [16]byte
	for i := range b {
		b[i] = byte(rng.IntN(4))
	}
	return netip.AddrFrom16(b)
}

func testRandomPrefix(rng *rand.Rand, v4 bool) netip.Prefix {
	addr := testRandomAddr(rng, v4)
	return netip.PrefixFrom(addr, 1+rng.IntN(addr.BitLen())).Masked()
}
