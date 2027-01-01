package main

import (
	"encoding/binary"
	"net/netip"

	"geoip-builder/internal/consensus"
	"geoip-builder/internal/enrich"
)

// pendingRecord holds a finalized block waiting in the coalescing stack.
type pendingRecord struct {
	prefix  netip.Prefix
	key     coalesceKey
	merged  consensus.MergedRecord
	netInfo enrich.NetworkInfo
}

type coalesceKey struct {
	country         string
	registryCountry string
	state           string
	city            string
	cityRu          string
	postal          string
	lat             float64
	lon             float64
	confidence      int
	snapped         bool
	asn             uint32
	asOrg           string
	networkType     string
	cloudProvider   string
	isDatacenter    bool
	isMobile        bool
	isVPN           bool
	isTor           bool
	isPrivateRelay  bool
	isAnycast       bool
	isBogon         bool
	isThreat        bool
}

func makeCoalesceKey(m consensus.MergedRecord, n enrich.NetworkInfo) coalesceKey {
	return coalesceKey{
		country:         m.Country,
		registryCountry: m.RegistryCountry,
		state:           m.State,
		city:            m.City,
		cityRu:          m.CityRu,
		postal:          m.Postal,
		lat:             m.Latitude,
		lon:             m.Longitude,
		confidence:      m.Confidence,
		snapped:         m.Snapped,
		asn:             n.ASN,
		asOrg:           n.ASOrg,
		networkType:     n.NetworkType,
		cloudProvider:   n.CloudProvider,
		isDatacenter:    n.IsDatacenter,
		isMobile:        n.IsMobile,
		isVPN:           n.IsVPN,
		isTor:           n.IsTor,
		isPrivateRelay:  n.IsPrivateRelay,
		isAnycast:       n.IsAnycast,
		isBogon:         n.IsBogon,
		isThreat:        n.IsThreat,
	}
}

// prefixCoalescer merges adjacent sibling IPv4 prefixes with identical geo and
// network attributes into their parent CIDR before emitting them to disk.
// Memory is O(32) — at most one pending entry per prefix length.
type prefixCoalescer struct {
	stack  []pendingRecord
	emit   func(prefix netip.Prefix, m consensus.MergedRecord, n enrich.NetworkInfo)
	merged int
}

func newPrefixCoalescer(emit func(netip.Prefix, consensus.MergedRecord, enrich.NetworkInfo)) *prefixCoalescer {
	return &prefixCoalescer{
		stack: make([]pendingRecord, 0, 32),
		emit:  emit,
	}
}

func (c *prefixCoalescer) Push(prefix netip.Prefix, m consensus.MergedRecord, n enrich.NetworkInfo) {
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() {
		c.Flush()
		c.emit(prefix, m, n)
		return
	}

	cur := pendingRecord{
		prefix:  prefix,
		key:     makeCoalesceKey(m, n),
		merged:  m,
		netInfo: n,
	}

	// If cur does not immediately follow the top of the stack (or cannot ever
	// merge with it), flush the stack to keep memory bounded and output ordered.
	for len(c.stack) > 0 {
		top := c.stack[len(c.stack)-1]
		if parent, ok := mergeSiblingV4(top.prefix, cur.prefix); ok && top.key == cur.key {
			c.stack = c.stack[:len(c.stack)-1]
			cur.prefix = parent
			c.merged++
			continue
		}
		// Can cur still be the left sibling of a future prefix while top is a
		// larger prefix that precedes it? Keep stack only if top.prefix.Bits() < cur.prefix.Bits()
		// and top.key == cur.key; otherwise flush top.
		if top.prefix.Bits() < cur.prefix.Bits() && top.key == cur.key && isAdjacentV4(top.prefix, cur.prefix) {
			break
		}
		c.Flush()
		break
	}
	c.stack = append(c.stack, cur)
}

func (c *prefixCoalescer) Flush() {
	for _, rec := range c.stack {
		c.emit(rec.prefix, rec.merged, rec.netInfo)
	}
	c.stack = c.stack[:0]
}

func isAdjacentV4(a, b netip.Prefix) bool {
	if !a.Addr().Is4() || !b.Addr().Is4() {
		return false
	}
	ab := a.Addr().As4()
	aStart := binary.BigEndian.Uint32(ab[:])
	aEnd := aStart | ((uint32(1) << (32 - a.Bits())) - 1)
	bb := b.Addr().As4()
	bStart := binary.BigEndian.Uint32(bb[:])
	return aEnd != ^uint32(0) && aEnd+1 == bStart
}

// mergeSiblingV4 returns the parent /k-1 prefix if a and b are exact aligned
// left/right siblings of the same /k length.
func mergeSiblingV4(a, b netip.Prefix) (netip.Prefix, bool) {
	if !a.Addr().Is4() || !b.Addr().Is4() || a.Bits() != b.Bits() || a.Bits() == 0 {
		return netip.Prefix{}, false
	}
	bits := a.Bits()
	ab := a.Addr().As4()
	bb := b.Addr().As4()
	aStart := binary.BigEndian.Uint32(ab[:])
	bStart := binary.BigEndian.Uint32(bb[:])
	size := uint32(1) << (32 - bits)
	// a must be aligned to 2*size (left half) and b must be a + size (right half)
	parentMask := ^(2*size - 1)
	if aStart&parentMask != aStart || aStart+size != bStart {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(a.Addr(), bits-1).Masked(), true
}
