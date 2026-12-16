package server

import (
	"cmp"
	"encoding/binary"
	"math"
	"net/netip"
	"slices"
)

// networkSet answers "is this address in any of these networks" in time that
// grows with the logarithm of the list, not the list. The networks are folded
// into sorted, non-overlapping address ranges per family, built once at deploy
// and never mutated afterwards, so lookups take no lock.
//
// containsAddr (a linear scan) stays the matcher for --allow-ip, --deny-ip and
// --rate-limit-exempt, whose lists are typed by hand and short; this is for the
// deny rules file, whose lists are generated and run to thousands.
type networkSet struct {
	v4 []ipv4Range
	v6 []ipv6Range
}

type ipv4Range struct{ lo, hi uint32 }

type ipv6Range struct{ lo, hi uint128 }

// uint128 is an IPv6 address as two big-endian halves, ordered hi first.
type uint128 struct{ hi, lo uint64 }

func (a uint128) compare(b uint128) int {
	if c := cmp.Compare(a.hi, b.hi); c != 0 {
		return c
	}
	return cmp.Compare(a.lo, b.lo)
}

func (a uint128) isMax() bool {
	return a.hi == math.MaxUint64 && a.lo == math.MaxUint64
}

func (a uint128) next() uint128 {
	if a.lo == math.MaxUint64 {
		return uint128{hi: a.hi + 1}
	}
	return uint128{hi: a.hi, lo: a.lo + 1}
}

// newNetworkSet compiles the prefixes. They are expected already validated
// (parseIPPrefix): plain IPv4 or IPv6, no IPv4-mapped form.
func newNetworkSet(prefixes []netip.Prefix) *networkSet {
	set := &networkSet{}

	for _, prefix := range prefixes {
		prefix = prefix.Masked()
		if prefix.Addr().Is4() {
			set.v4 = append(set.v4, ipv4RangeOf(prefix))
		} else {
			set.v6 = append(set.v6, ipv6RangeOf(prefix))
		}
	}

	set.v4 = mergeIPv4Ranges(set.v4)
	set.v6 = mergeIPv6Ranges(set.v6)

	return set
}

// contains reports whether addr falls inside any of the set's networks. The
// zero Addr is in none of them.
func (s *networkSet) contains(addr netip.Addr) bool {
	if s == nil || !addr.IsValid() {
		return false
	}

	addr = normalizeAddr(addr)
	if addr.Is4() {
		b := addr.As4()
		return containsIPv4(s.v4, binary.BigEndian.Uint32(b[:]))
	}

	b := addr.As16()
	return containsIPv6(s.v6, uint128{hi: binary.BigEndian.Uint64(b[:8]), lo: binary.BigEndian.Uint64(b[8:])})
}

// Private

// containsIPv4 finds the last range starting at or below x and checks x is not
// past its end. Hand-rolled rather than sort.Search so the hot path makes no
// closure and no allocation.
func containsIPv4(ranges []ipv4Range, x uint32) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ranges[mid].lo <= x {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	return lo > 0 && ranges[lo-1].hi >= x
}

func containsIPv6(ranges []ipv6Range, x uint128) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ranges[mid].lo.compare(x) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	return lo > 0 && ranges[lo-1].hi.compare(x) >= 0
}

func ipv4RangeOf(prefix netip.Prefix) ipv4Range {
	b := prefix.Addr().As4()
	lo := binary.BigEndian.Uint32(b[:])
	hostMask := uint32((uint64(1) << (32 - prefix.Bits())) - 1)

	return ipv4Range{lo: lo, hi: lo | hostMask}
}

func ipv6RangeOf(prefix netip.Prefix) ipv6Range {
	b := prefix.Addr().As16()
	lo := uint128{hi: binary.BigEndian.Uint64(b[:8]), lo: binary.BigEndian.Uint64(b[8:])}

	hostBits := 128 - prefix.Bits()
	var mask uint128
	if hostBits >= 64 {
		mask.lo = math.MaxUint64
		mask.hi = lowBits(hostBits - 64)
	} else {
		mask.lo = lowBits(hostBits)
	}

	return ipv6Range{lo: lo, hi: uint128{hi: lo.hi | mask.hi, lo: lo.lo | mask.lo}}
}

// lowBits returns a uint64 with its n lowest bits set, for n in [0, 64].
func lowBits(n int) uint64 {
	if n >= 64 {
		return math.MaxUint64
	}
	return (uint64(1) << n) - 1
}

// mergeIPv4Ranges sorts and folds overlapping or adjacent ranges together, so
// the search sees disjoint ranges in order.
func mergeIPv4Ranges(ranges []ipv4Range) []ipv4Range {
	if len(ranges) == 0 {
		return nil
	}

	slices.SortFunc(ranges, func(a, b ipv4Range) int { return cmp.Compare(a.lo, b.lo) })

	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		// The MaxUint32 guard keeps hi+1 from wrapping to zero at the top of
		// the address space.
		if last.hi == math.MaxUint32 || r.lo <= last.hi+1 {
			last.hi = max(last.hi, r.hi)
			continue
		}
		merged = append(merged, r)
	}

	// A copy, not a reslice: the set lives as long as the deployment, and a
	// reslice would keep every pre-merge range alive with it.
	return slices.Clone(merged)
}

func mergeIPv6Ranges(ranges []ipv6Range) []ipv6Range {
	if len(ranges) == 0 {
		return nil
	}

	slices.SortFunc(ranges, func(a, b ipv6Range) int { return a.lo.compare(b.lo) })

	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if last.hi.isMax() || r.lo.compare(last.hi.next()) <= 0 {
			if r.hi.compare(last.hi) > 0 {
				last.hi = r.hi
			}
			continue
		}
		merged = append(merged, r)
	}

	// A copy, not a reslice: the set lives as long as the deployment, and a
	// reslice would keep every pre-merge range alive with it.
	return slices.Clone(merged)
}
