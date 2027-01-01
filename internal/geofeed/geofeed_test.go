package geofeed

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestLookupCoveringOnlyAndSplitPrefix(t *testing.T) {
	csvData := "" +
		"# comment\n" +
		"10.0.0.0/16,DE,DE-HE,Frankfurt,60311\n" +
		"10.0.5.0/24,GB,GB-ENG,London,EC2N\n" +
		"20.1.0.0/24,FR,FR-IDF,Paris,75001\n"

	p := filepath.Join(t.TempDir(), "feed.csv")
	if err := os.WriteFile(p, []byte(csvData), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	idx, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	// Narrow /24 geofeed (20.1.0.0/24) must NOT match broader /16 block (20.1.0.0/16).
	if got := idx.Lookup(netip.MustParsePrefix("20.1.0.0/16")); got != nil {
		t.Fatalf("narrow /24 geofeed leaked onto /16 block: %+v", got)
	}
	// Exact /24 matches.
	if got := idx.Lookup(netip.MustParsePrefix("20.1.0.0/24")); got == nil || got.City != "Paris" {
		t.Fatalf("expected Paris for 20.1.0.0/24, got %+v", got)
	}

	// Most-specific covering match wins for 10.0.5.0/24 (London, not Frankfurt).
	if got := idx.Lookup(netip.MustParsePrefix("10.0.5.0/24")); got == nil || got.Country != "GB" {
		t.Fatalf("expected GB/London for 10.0.5.0/24, got %+v", got)
	}
	if got := idx.Lookup(netip.MustParsePrefix("10.0.6.0/24")); got == nil || got.Country != "DE" {
		t.Fatalf("expected DE/Frankfurt for 10.0.6.0/24, got %+v", got)
	}

	// SplitPrefix carves 10.0.5.0/24 cleanly out of 10.0.0.0/16.
	subs := idx.SplitPrefix(netip.MustParsePrefix("10.0.0.0/16"))
	if len(subs) <= 1 {
		t.Fatalf("expected 10.0.0.0/16 to be split around 10.0.5.0/24, got %v", subs)
	}
	sawLondon := false
	sawFrankfurt := false
	var totalIPs uint64
	for _, sub := range subs {
		totalIPs += uint64(1) << (32 - sub.Bits())
		e := idx.Lookup(sub)
		if sub == netip.MustParsePrefix("10.0.5.0/24") {
			if e == nil || e.Country != "GB" {
				t.Fatalf("expected GB for split 10.0.5.0/24, got %+v", e)
			}
			sawLondon = true
		} else {
			if e == nil || e.Country != "DE" {
				t.Fatalf("expected DE for sibling %s, got %+v", sub, e)
			}
			sawFrankfurt = true
		}
	}
	if totalIPs != 65536 {
		t.Fatalf("split prefixes covered %d IPs, want 65536", totalIPs)
	}
	if !sawLondon || !sawFrankfurt {
		t.Fatalf("missing expected split coverage: london=%v frankfurt=%v", sawLondon, sawFrankfurt)
	}

	// Unaffected prefix returns unchanged.
	unchanged := idx.SplitPrefix(netip.MustParsePrefix("192.0.2.0/24"))
	if len(unchanged) != 1 || unchanged[0] != netip.MustParsePrefix("192.0.2.0/24") {
		t.Fatalf("unexpected split of unrelated prefix: %v", unchanged)
	}
}
