// Package refdata holds compile-time reference tables: country names,
// continent maps, calling codes, currencies, EU membership, source-priority
// tables, and the CIS country set used to decide whether to consult Sypex.
package refdata

// SourcePriority defines per-country preference order for picking the primary
// candidate when sources disagree. The earlier in the list, the higher the
// trust for that region.
//
// Reasoning:
//   - Sypex is run by a Russian team with strong RIPE/RU coverage → CIS
//   - IP2Location is strong in Asia (their HQ is Malaysia)
//   - MaxMind dominates the western market (US/EU/global ASN coverage)
//   - DB-IP is the seed (defines which CIDR blocks exist) — last resort
//
// This is a TIE-BREAKER, not the only signal. Consensus voting still wins
// over priority: if 2 of 3 sources agree on the city, that beats priority.
var SourcePriority = map[string][]string{
	// CIS countries — Sypex first after verified geofeeds
	"RU": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"BY": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"UA": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"KZ": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"KG": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"UZ": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"TJ": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"AM": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"AZ": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"MD": {"geofeed-verified", "geofeed", "sypex", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},

	// Asian markets where IP2Location historically excels
	"CN": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"JP": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"KR": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"VN": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"TH": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"MY": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"SG": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"ID": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"PH": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
	"IN": {"geofeed-verified", "geofeed", "ip2loc", "maxmind", "ipinfo", "geofeed-public", "dbip"},
}

// DefaultPriority is used for countries not in the table above.
var DefaultPriority = []string{"geofeed-verified", "geofeed", "maxmind", "ip2loc", "ipinfo", "geofeed-public", "dbip"}

// CISCountries — used by the orchestrator to decide whether to query Sypex.
var CISCountries = map[string]bool{
	"RU": true, "UA": true, "BY": true, "KZ": true,
	"KG": true, "UZ": true, "TJ": true, "AM": true, "AZ": true, "MD": true,
}

// PriorityFor returns the priority list for a country (or DefaultPriority).
func PriorityFor(country string) []string {
	if p, ok := SourcePriority[country]; ok {
		return p
	}
	return DefaultPriority
}

// PriorityRank returns the rank of `source` for `country` (lower = better).
// Returns a high number if not in the priority list.
func PriorityRank(source, country string) int {
	list := PriorityFor(country)
	for i, s := range list {
		if s == source {
			return i
		}
	}
	return 100
}
