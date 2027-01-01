package main

import (
	"net/netip"
	"testing"

	"geoip-builder/internal/consensus"
	"geoip-builder/internal/enrich"
)

func TestPrefixCoalescer(t *testing.T) {
	var emitted []netip.Prefix
	c := newPrefixCoalescer(func(p netip.Prefix, _ consensus.MergedRecord, _ enrich.NetworkInfo) {
		emitted = append(emitted, p)
	})

	same := consensus.MergedRecord{Country: "RU", City: "Moscow", Confidence: 85}
	diff := consensus.MergedRecord{Country: "RU", City: "Kazan", Confidence: 85}
	netInfo := enrich.NetworkInfo{ASN: 12345}

	// Four consecutive /24s with identical records -> single /22
	c.Push(netip.MustParsePrefix("10.0.0.0/24"), same, netInfo)
	c.Push(netip.MustParsePrefix("10.0.1.0/24"), same, netInfo)
	c.Push(netip.MustParsePrefix("10.0.2.0/24"), same, netInfo)
	c.Push(netip.MustParsePrefix("10.0.3.0/24"), same, netInfo)
	// Different city -> stays separate /24
	c.Push(netip.MustParsePrefix("10.0.4.0/24"), diff, netInfo)
	c.Flush()

	if len(emitted) != 2 {
		t.Fatalf("expected 2 coalesced prefixes, got %d: %v", len(emitted), emitted)
	}
	if emitted[0] != netip.MustParsePrefix("10.0.0.0/22") {
		t.Errorf("emitted[0] = %s, want 10.0.0.0/22", emitted[0])
	}
	if emitted[1] != netip.MustParsePrefix("10.0.4.0/24") {
		t.Errorf("emitted[1] = %s, want 10.0.4.0/24", emitted[1])
	}
	if c.merged != 3 {
		t.Errorf("expected 3 merges, got %d", c.merged)
	}
}
