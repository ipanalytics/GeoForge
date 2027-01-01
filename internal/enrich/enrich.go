// Package enrich loads optional network, ASN, cloud, privacy, anycast, bogon,
// and threat intelligence feeds and provides fast IP/prefix lookups for the
// GeoForge builder.
//
// All external files are optional: missing files are silently skipped so
// offline or partial builds always succeed.
package enrich

import (
	"bufio"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/oschwald/maxminddb-golang"
)

// NetworkInfo holds enriched network, privacy, and threat attributes for an IP
// prefix. Zero-value fields are omitted or false.
type NetworkInfo struct {
	ASN            uint32
	ASOrg          string
	NetworkType    string // "isp" | "hosting" | "business" | "education" | "content" | "backbone" | ""
	CloudProvider  string // "aws" | "gcp" | "cloudflare" | "oracle" | "fastly" | ""
	CloudRegion    string
	IsDatacenter   bool
	IsMobile       bool
	IsVPN          bool
	IsTor          bool
	IsPrivateRelay bool
	IsAnycast      bool
	IsBogon        bool
	IsThreat       bool
}

// CloudGeo holds country/state/city derived from an authoritative cloud region
// (e.g. AWS eu-central-1 -> DE, Hesse, Frankfurt).
type CloudGeo struct {
	Country string
	State   string
	City    string
}

type v4Span struct {
	start uint32
	end   uint32
	bits  int
	val   string
}

type u128 struct {
	hi uint64
	lo uint64
}

func u128FromAddr6(addr netip.Addr) u128 {
	b := addr.As16()
	return u128{
		hi: binary.BigEndian.Uint64(b[0:8]),
		lo: binary.BigEndian.Uint64(b[8:16]),
	}
}

func u128Cmp(a, b u128) int {
	if a.hi < b.hi {
		return -1
	}
	if a.hi > b.hi {
		return 1
	}
	if a.lo < b.lo {
		return -1
	}
	if a.lo > b.lo {
		return 1
	}
	return 0
}

func bounds6(p netip.Prefix) (u128, u128) {
	p = p.Masked()
	start := u128FromAddr6(p.Addr())
	hostBits := 128 - p.Bits()
	if hostBits <= 0 {
		return start, start
	}
	if hostBits >= 128 {
		return u128{}, u128{hi: ^uint64(0), lo: ^uint64(0)}
	}
	if hostBits <= 64 {
		maskLo := (^uint64(0)) >> (64 - hostBits)
		return start, u128{hi: start.hi, lo: start.lo | maskLo}
	}
	maskHi := (^uint64(0)) >> (128 - hostBits)
	return start, u128{hi: start.hi | maskHi, lo: ^uint64(0)}
}

type v6Span struct {
	start u128
	end   u128
	bits  int
	val   string
}

type prefixSet struct {
	v4      []v4Span
	maxEnd  []uint32
	v6      []v6Span
	maxEnd6 []u128
}

func (ps *prefixSet) add(pfx netip.Prefix, val string) {
	if !pfx.IsValid() {
		return
	}
	pfx = pfx.Masked()
	if pfx.Addr().Is4() {
		s, e := bounds4(pfx)
		ps.v4 = append(ps.v4, v4Span{start: s, end: e, bits: pfx.Bits(), val: val})
	} else {
		s6, e6 := bounds6(pfx)
		ps.v6 = append(ps.v6, v6Span{start: s6, end: e6, bits: pfx.Bits(), val: val})
	}
}

func (ps *prefixSet) finalize() {
	sort.Slice(ps.v4, func(i, j int) bool {
		if ps.v4[i].start != ps.v4[j].start {
			return ps.v4[i].start < ps.v4[j].start
		}
		return ps.v4[i].bits > ps.v4[j].bits
	})
	ps.maxEnd = make([]uint32, len(ps.v4))
	var cur uint32
	for i := range ps.v4 {
		if ps.v4[i].end > cur {
			cur = ps.v4[i].end
		}
		ps.maxEnd[i] = cur
	}
	sort.Slice(ps.v6, func(i, j int) bool {
		if c := u128Cmp(ps.v6[i].start, ps.v6[j].start); c != 0 {
			return c < 0
		}
		return ps.v6[i].bits > ps.v6[j].bits
	})
	ps.maxEnd6 = make([]u128, len(ps.v6))
	var cur6 u128
	for i := range ps.v6 {
		if u128Cmp(ps.v6[i].end, cur6) > 0 {
			cur6 = ps.v6[i].end
		}
		ps.maxEnd6[i] = cur6
	}
}

func (ps *prefixSet) match(addr netip.Addr) (string, bool) {
	if addr.Is4() {
		if len(ps.v4) == 0 {
			return "", false
		}
		ip := addr.As4()
		n := binary.BigEndian.Uint32(ip[:])
		i := sort.Search(len(ps.v4), func(i int) bool {
			return ps.v4[i].start > n
		})
		bestBits := -1
		var bestVal string
		for j := i - 1; j >= 0; j-- {
			if ps.maxEnd[j] < n {
				break
			}
			sp := ps.v4[j]
			if n >= sp.start && n <= sp.end && sp.bits > bestBits {
				bestBits = sp.bits
				bestVal = sp.val
			}
		}
		return bestVal, bestBits >= 0
	}
	if len(ps.v6) == 0 {
		return "", false
	}
	n6 := u128FromAddr6(addr)
	i := sort.Search(len(ps.v6), func(i int) bool {
		return u128Cmp(ps.v6[i].start, n6) > 0
	})
	bestBits := -1
	var bestVal string
	for j := i - 1; j >= 0; j-- {
		if u128Cmp(ps.maxEnd6[j], n6) < 0 {
			break
		}
		sp := ps.v6[j]
		if u128Cmp(n6, sp.start) >= 0 && u128Cmp(n6, sp.end) <= 0 && sp.bits > bestBits {
			bestBits = sp.bits
			bestVal = sp.val
		}
	}
	return bestVal, bestBits >= 0
}

type asnRangeV4 struct {
	start uint32
	end   uint32
	asn   uint32
	org   string
}

type asnRangeV6 struct {
	start u128
	end   u128
	asn   uint32
	org   string
}

// Engine holds all loaded enrichment indexes.
type Engine struct {
	mmASN      *maxminddb.Reader
	blackroute *maxminddb.Reader
	dbipASN    []asnRangeV4
	dbipASN6   []asnRangeV6
	peeringDB  map[uint32]string // ASN -> normalized network_type

	clouds       prefixSet // val = "provider|region"
	datacenters  prefixSet
	vpns         prefixSet
	privateRelay prefixSet
	anycast      prefixSet
	threats      prefixSet
	torExits     map[netip.Addr]struct{}

	LoadedFeeds []string
}

// Load reads all available enrichment files under dataDir.
func Load(dataDir string) *Engine {
	e := &Engine{
		peeringDB: make(map[uint32]string),
		torExits:  make(map[netip.Addr]struct{}),
	}

	// Built-in well-known anycast prefixes (DNS / public resolvers).
	for _, cidr := range []string{
		"1.1.1.0/24", "1.0.0.0/24",
		"8.8.8.0/24", "8.8.4.0/24",
		"9.9.9.0/24", "149.112.112.0/24",
		"208.67.222.0/24", "208.67.220.0/24",
		"2606:4700:4700::/48", "2001:4860:4860::/48",
	} {
		if p, err := netip.ParsePrefix(cidr); err == nil {
			e.anycast.add(p, "anycast")
		}
	}

	// GeoLite2-ASN.mmdb
	if r, err := maxminddb.Open(filepath.Join(dataDir, "GeoLite2-ASN.mmdb")); err == nil {
		e.mmASN = r
		e.LoadedFeeds = append(e.LoadedFeeds, "GeoLite2-ASN")
	}

	// DB-IP ASN Lite CSV
	if err := e.loadDBIPASN(filepath.Join(dataDir, "dbip-asn-lite.csv")); err == nil && len(e.dbipASN) > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "DB-IP-ASN")
	}

	// PeeringDB network types
	if err := e.loadPeeringDB(filepath.Join(dataDir, "peeringdb-net.json")); err == nil && len(e.peeringDB) > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "PeeringDB")
	}

	// Cloud ranges
	cloudsDir := filepath.Join(dataDir, "clouds")
	if n := e.loadAWS(filepath.Join(cloudsDir, "aws-ip-ranges.json")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "AWS")
	}
	if n := e.loadGCP(filepath.Join(cloudsDir, "gcp-ip-ranges.json")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "GCP")
	}
	cfCount := e.loadCloudflare(filepath.Join(cloudsDir, "cloudflare-v4.txt")) +
		e.loadCloudflare(filepath.Join(cloudsDir, "cloudflare-v6.txt"))
	if cfCount > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Cloudflare")
	}
	if n := e.loadOracle(filepath.Join(cloudsDir, "oracle-ip-ranges.json")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Oracle-Cloud")
	}
	if n := e.loadFastly(filepath.Join(cloudsDir, "fastly-ip-list.json")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Fastly")
	}

	// Privacy & threat lists
	listsDir := filepath.Join(dataDir, "lists")
	if n := e.loadTorExits(filepath.Join(listsDir, "tor-exit.txt")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Tor")
	}
	if n := e.loadCIDRFile(filepath.Join(listsDir, "datacenter.txt"), &e.datacenters, "dc"); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Datacenter-List")
	}
	if n := e.loadCIDRFile(filepath.Join(listsDir, "vpn.txt"), &e.vpns, "vpn"); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "VPN-List")
	}
	if n := e.loadPrivateRelayCSV(filepath.Join(dataDir, "geofeeds", "icloud-private-relay.csv")); n > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "iCloud-Relay")
	}
	dropCount := e.loadSpamhausDROP(filepath.Join(listsDir, "spamhaus-drop-v4.json")) +
		e.loadSpamhausDROP(filepath.Join(listsDir, "spamhaus-drop-v6.json"))
	if dropCount > 0 {
		e.LoadedFeeds = append(e.LoadedFeeds, "Spamhaus-DROP")
	}

	// Optional BlackRoute MMDB (github.com/ipanalytics/BlackRoute)
	if r, err := maxminddb.Open(filepath.Join(dataDir, "blackroute.mmdb")); err == nil {
		e.blackroute = r
		e.LoadedFeeds = append(e.LoadedFeeds, "BlackRoute")
	}

	e.clouds.finalize()
	e.datacenters.finalize()
	e.vpns.finalize()
	e.privateRelay.finalize()
	e.anycast.finalize()
	e.threats.finalize()
	return e
}

// Close releases any open MMDB readers.
func (e *Engine) Close() {
	if e == nil {
		return
	}
	if e.mmASN != nil {
		_ = e.mmASN.Close()
	}
	if e.blackroute != nil {
		_ = e.blackroute.Close()
	}
}

type mmASNRecord struct {
	ASN uint32 `maxminddb:"autonomous_system_number"`
	Org string `maxminddb:"autonomous_system_organization"`
}

// Lookup returns NetworkInfo for addr.
func (e *Engine) Lookup(addr netip.Addr) NetworkInfo {
	var info NetworkInfo
	if !addr.IsValid() {
		return info
	}
	info.IsBogon = IsBogon(addr)
	if e == nil {
		return info
	}

	var netIP net.IP
	if addr.Is4() {
		b := addr.As4()
		netIP = net.IP(b[:])
	} else {
		b := addr.As16()
		netIP = net.IP(b[:])
	}

	// ASN: GeoLite2-ASN first, then DB-IP ASN fallback.
	if e.mmASN != nil {
		var rec mmASNRecord
		if err := e.mmASN.Lookup(netIP, &rec); err == nil && rec.ASN != 0 {
			info.ASN = rec.ASN
			info.ASOrg = strings.TrimSpace(rec.Org)
		}
	}
	if info.ASN == 0 {
		if addr.Is4() && len(e.dbipASN) > 0 {
			if asn, org := e.lookupDBIPASN(addr); asn != 0 {
				info.ASN = asn
				info.ASOrg = org
			}
		} else if addr.Is6() && len(e.dbipASN6) > 0 {
			if asn, org := e.lookupDBIPASN6(addr); asn != 0 {
				info.ASN = asn
				info.ASOrg = org
			}
		}
	}

	// Cloud provider + region
	if val, ok := e.clouds.match(addr); ok {
		parts := strings.SplitN(val, "|", 2)
		info.CloudProvider = parts[0]
		if len(parts) > 1 {
			info.CloudRegion = parts[1]
		}
		info.IsDatacenter = true
	}

	if _, ok := e.datacenters.match(addr); ok {
		info.IsDatacenter = true
	}
	if _, ok := e.vpns.match(addr); ok {
		info.IsVPN = true
	}
	if _, ok := e.torExits[addr]; ok {
		info.IsTor = true
	}
	if _, ok := e.privateRelay.match(addr); ok {
		info.IsPrivateRelay = true
	}
	if _, ok := e.anycast.match(addr); ok {
		info.IsAnycast = true
	}
	if _, ok := e.threats.match(addr); ok {
		info.IsThreat = true
	}
	if !info.IsThreat && e.blackroute != nil {
		var br map[string]any
		if err := e.blackroute.Lookup(netIP, &br); err == nil && len(br) > 0 {
			info.IsThreat = true
		}
	}

	// Network type from PeeringDB, with heuristic fallback.
	if info.ASN != 0 {
		if nt, ok := e.peeringDB[info.ASN]; ok {
			info.NetworkType = nt
		}
	}
	if info.NetworkType == "" {
		info.NetworkType = inferNetworkType(info.ASOrg, info.IsDatacenter)
	}
	if !info.IsDatacenter && isMobileCarrier(info.ASOrg) {
		info.IsMobile = true
	}
	return info
}

func isMobileCarrier(org string) bool {
	low := strings.ToLower(org)
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"mobile", "cellular", "wireless", "vodafone", "t-mobile", "tmobile",
		"verizon wireless", "at&t mobility", "orange mobile", "telefonica moviles",
		"megafon", "vimpelcom", "beeline", "mts pjsc", "tele2", "kyivstar",
		"lifecell", "china mobile", "china unicom", "ntt docomo", "kddi", "softbank mobile",
		"sk telecom", "kt corp", "lg uplus", "airtel", "reliance jio", "o2 ", "ee limited",
		"three uk", "bouygues telecom", "sfr mobile", "telcel", "claro", "movistar",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// CloudRegionGeo maps a known cloud provider + region to a canonical geo hint.
func CloudRegionGeo(provider, region string) (CloudGeo, bool) {
	if provider == "" || region == "" {
		return CloudGeo{}, false
	}
	g, ok := cloudRegionMap[provider+"|"+strings.ToLower(strings.TrimSpace(region))]
	return g, ok
}

// IsBogon reports whether addr belongs to RFC 6890 special-purpose, private,
// loopback, link-local, CGNAT, documentation, or multicast ranges.
func IsBogon(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	if addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range extraBogonPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

var extraBogonPrefixes = mustParsePrefixes([]string{
	"0.0.0.0/8",
	"100.64.0.0/10",   // CGNAT RFC 6598
	"192.0.0.0/24",    // IETF Protocol Assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // Benchmarking
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // Reserved
	"255.255.255.255/32",
	"2001:db8::/32", // Documentation IPv6
})

func mustParsePrefixes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func inferNetworkType(org string, isDC bool) string {
	if isDC {
		return "hosting"
	}
	low := strings.ToLower(org)
	if low == "" {
		return ""
	}
	switch {
	case strings.Contains(low, "university") || strings.Contains(low, "college") ||
		strings.Contains(low, "academic") || strings.Contains(low, "school") ||
		strings.Contains(low, "research"):
		return "education"
	case strings.Contains(low, "hosting") || strings.Contains(low, "cloud") ||
		strings.Contains(low, "datacenter") || strings.Contains(low, "data center") ||
		strings.Contains(low, "server") || strings.Contains(low, "digitalocean") ||
		strings.Contains(low, "hetzner") || strings.Contains(low, "ovh") ||
		strings.Contains(low, "linode") || strings.Contains(low, "vultr") ||
		strings.Contains(low, "amazon") || strings.Contains(low, "google llc") ||
		strings.Contains(low, "microsoft") || strings.Contains(low, "oracle"):
		return "hosting"
	}
	return ""
}

func normalizePeeringDBType(t string) string {
	low := strings.ToLower(strings.TrimSpace(t))
	switch {
	case strings.Contains(low, "cable/dsl/isp"):
		return "isp"
	case strings.Contains(low, "content"):
		return "content"
	case strings.Contains(low, "nsp") || strings.Contains(low, "network services"):
		return "backbone"
	case strings.Contains(low, "enterprise"):
		return "business"
	case strings.Contains(low, "educational") || strings.Contains(low, "research"):
		return "education"
	default:
		return ""
	}
}

// --- Feed loaders -----------------------------------------------------------

func (e *Engine) loadDBIPASN(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	for {
		rec, err := r.Read()
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		if len(rec) < 4 {
			continue
		}
		sAddr, err1 := netip.ParseAddr(strings.TrimSpace(rec[0]))
		eAddr, err2 := netip.ParseAddr(strings.TrimSpace(rec[1]))
		if err1 != nil || err2 != nil {
			continue
		}
		asn64, err := strconv.ParseUint(strings.TrimSpace(rec[2]), 10, 32)
		if err != nil || asn64 == 0 {
			continue
		}
		org := strings.TrimSpace(rec[3])
		if sAddr.Is4() && eAddr.Is4() {
			sb := sAddr.As4()
			eb := eAddr.As4()
			e.dbipASN = append(e.dbipASN, asnRangeV4{
				start: binary.BigEndian.Uint32(sb[:]),
				end:   binary.BigEndian.Uint32(eb[:]),
				asn:   uint32(asn64),
				org:   org,
			})
		} else if sAddr.Is6() && eAddr.Is6() {
			e.dbipASN6 = append(e.dbipASN6, asnRangeV6{
				start: u128FromAddr6(sAddr),
				end:   u128FromAddr6(eAddr),
				asn:   uint32(asn64),
				org:   org,
			})
		}
	}
	sort.Slice(e.dbipASN, func(i, j int) bool {
		return e.dbipASN[i].start < e.dbipASN[j].start
	})
	sort.Slice(e.dbipASN6, func(i, j int) bool {
		return u128Cmp(e.dbipASN6[i].start, e.dbipASN6[j].start) < 0
	})
	return nil
}

func (e *Engine) lookupDBIPASN6(addr netip.Addr) (uint32, string) {
	n := u128FromAddr6(addr)
	i := sort.Search(len(e.dbipASN6), func(i int) bool {
		return u128Cmp(e.dbipASN6[i].start, n) > 0
	})
	if i == 0 {
		return 0, ""
	}
	r := e.dbipASN6[i-1]
	if u128Cmp(n, r.start) >= 0 && u128Cmp(n, r.end) <= 0 {
		return r.asn, r.org
	}
	return 0, ""
}

func (e *Engine) lookupDBIPASN(addr netip.Addr) (uint32, string) {
	b := addr.As4()
	n := binary.BigEndian.Uint32(b[:])
	i := sort.Search(len(e.dbipASN), func(i int) bool {
		return e.dbipASN[i].start > n
	})
	if i == 0 {
		return 0, ""
	}
	r := e.dbipASN[i-1]
	if n >= r.start && n <= r.end {
		return r.asn, r.org
	}
	return 0, ""
}

func (e *Engine) loadPeeringDB(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var payload struct {
		Data []struct {
			ASN      uint32 `json:"asn"`
			InfoType string `json:"info_type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	for _, item := range payload.Data {
		if item.ASN == 0 {
			continue
		}
		if nt := normalizePeeringDBType(item.InfoType); nt != "" {
			e.peeringDB[item.ASN] = nt
		}
	}
	return nil
}

func (e *Engine) loadAWS(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var payload struct {
		Prefixes []struct {
			IPPrefix string `json:"ip_prefix"`
			Region   string `json:"region"`
		} `json:"prefixes"`
		IPv6Prefixes []struct {
			IPv6Prefix string `json:"ipv6_prefix"`
			Region     string `json:"region"`
		} `json:"ipv6_prefixes"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	count := 0
	for _, p := range payload.Prefixes {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(p.IPPrefix)); err == nil {
			e.clouds.add(pfx, "aws|"+strings.ToLower(p.Region))
			count++
		}
	}
	for _, p := range payload.IPv6Prefixes {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(p.IPv6Prefix)); err == nil {
			e.clouds.add(pfx, "aws|"+strings.ToLower(p.Region))
			count++
		}
	}
	return count
}

func (e *Engine) loadGCP(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var payload struct {
		Prefixes []struct {
			IPv4Prefix string `json:"ipv4Prefix"`
			IPv6Prefix string `json:"ipv6Prefix"`
			Scope      string `json:"scope"`
		} `json:"prefixes"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	count := 0
	for _, p := range payload.Prefixes {
		rawPfx := p.IPv4Prefix
		if rawPfx == "" {
			rawPfx = p.IPv6Prefix
		}
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(rawPfx)); err == nil {
			e.clouds.add(pfx, "gcp|"+strings.ToLower(p.Scope))
			count++
		}
	}
	return count
}

func (e *Engine) loadCloudflare(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	count := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if pfx, err := netip.ParsePrefix(line); err == nil {
			e.clouds.add(pfx, "cloudflare|")
			e.anycast.add(pfx, "cloudflare")
			count++
		}
	}
	return count
}

func (e *Engine) loadOracle(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var payload struct {
		Regions []struct {
			Region string `json:"region"`
			CIDRs  []struct {
				CIDR string `json:"cidr"`
			} `json:"cidrs"`
		} `json:"regions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	count := 0
	for _, reg := range payload.Regions {
		for _, c := range reg.CIDRs {
			if pfx, err := netip.ParsePrefix(strings.TrimSpace(c.CIDR)); err == nil {
				e.clouds.add(pfx, "oracle|"+strings.ToLower(reg.Region))
				count++
			}
		}
	}
	return count
}

func (e *Engine) loadFastly(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var payload struct {
		Addresses     []string `json:"addresses"`
		IPv6Addresses []string `json:"ipv6_addresses"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	count := 0
	for _, cidr := range append(payload.Addresses, payload.IPv6Addresses...) {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(cidr)); err == nil {
			e.clouds.add(pfx, "fastly|")
			e.anycast.add(pfx, "fastly")
			count++
		}
	}
	return count
}

func (e *Engine) loadTorExits(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	count := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if addr, err := netip.ParseAddr(line); err == nil {
			e.torExits[addr] = struct{}{}
			count++
		}
	}
	return count
}

func (e *Engine) loadCIDRFile(path string, target *prefixSet, val string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	count := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.IndexAny(line, " \t;"); i > 0 {
			line = line[:i]
		}
		if pfx, err := netip.ParsePrefix(line); err == nil {
			target.add(pfx, val)
			count++
		}
	}
	return count
}

func (e *Engine) loadPrivateRelayCSV(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	count := 0
	for {
		rec, err := r.Read()
		if err != nil {
			break
		}
		if len(rec) == 0 || strings.HasPrefix(strings.TrimSpace(rec[0]), "#") {
			continue
		}
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(rec[0])); err == nil {
			e.privateRelay.add(pfx, "icloud")
			count++
		}
	}
	return count
}

func (e *Engine) loadSpamhausDROP(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	count := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var item struct {
			CIDR string `json:"cidr"`
		}
		if err := json.Unmarshal([]byte(line), &item); err == nil && item.CIDR != "" {
			if pfx, err := netip.ParsePrefix(item.CIDR); err == nil {
				e.threats.add(pfx, "spamhaus-drop")
				count++
			}
		}
	}
	return count
}

func bounds4(p netip.Prefix) (uint32, uint32) {
	ip := p.Addr().As4()
	start := binary.BigEndian.Uint32(ip[:])
	hostBits := 32 - p.Bits()
	if hostBits <= 0 {
		return start, start
	}
	return start, start | ((uint32(1) << hostBits) - 1)
}

var cloudRegionMap = map[string]CloudGeo{
	// AWS
	"aws|us-east-1":      {Country: "US", State: "Virginia", City: "Ashburn"},
	"aws|us-east-2":      {Country: "US", State: "Ohio", City: "Columbus"},
	"aws|us-west-1":      {Country: "US", State: "California", City: "San Jose"},
	"aws|us-west-2":      {Country: "US", State: "Oregon", City: "Boardman"},
	"aws|ca-central-1":   {Country: "CA", State: "Quebec", City: "Montreal"},
	"aws|ca-west-1":      {Country: "CA", State: "Alberta", City: "Calgary"},
	"aws|eu-central-1":   {Country: "DE", State: "Hesse", City: "Frankfurt"},
	"aws|eu-central-2":   {Country: "CH", State: "Zurich", City: "Zurich"},
	"aws|eu-west-1":      {Country: "IE", State: "Leinster", City: "Dublin"},
	"aws|eu-west-2":      {Country: "GB", State: "England", City: "London"},
	"aws|eu-west-3":      {Country: "FR", State: "Ile-de-France", City: "Paris"},
	"aws|eu-north-1":     {Country: "SE", State: "Stockholm", City: "Stockholm"},
	"aws|eu-south-1":     {Country: "IT", State: "Lombardy", City: "Milan"},
	"aws|eu-south-2":     {Country: "ES", State: "Aragon", City: "Zaragoza"},
	"aws|ap-northeast-1": {Country: "JP", State: "Tokyo", City: "Tokyo"},
	"aws|ap-northeast-2": {Country: "KR", State: "Seoul", City: "Seoul"},
	"aws|ap-northeast-3": {Country: "JP", State: "Osaka", City: "Osaka"},
	"aws|ap-southeast-1": {Country: "SG", State: "", City: "Singapore"},
	"aws|ap-southeast-2": {Country: "AU", State: "New South Wales", City: "Sydney"},
	"aws|ap-southeast-3": {Country: "ID", State: "Jakarta", City: "Jakarta"},
	"aws|ap-southeast-4": {Country: "AU", State: "Victoria", City: "Melbourne"},
	"aws|ap-south-1":     {Country: "IN", State: "Maharashtra", City: "Mumbai"},
	"aws|ap-south-2":     {Country: "IN", State: "Telangana", City: "Hyderabad"},
	"aws|ap-east-1":      {Country: "HK", State: "", City: "Hong Kong"},
	"aws|sa-east-1":      {Country: "BR", State: "Sao Paulo", City: "Sao Paulo"},
	"aws|me-south-1":     {Country: "BH", State: "", City: "Manama"},
	"aws|me-central-1":   {Country: "AE", State: "Dubai", City: "Dubai"},
	"aws|il-central-1":   {Country: "IL", State: "Tel Aviv", City: "Tel Aviv"},
	"aws|af-south-1":     {Country: "ZA", State: "Western Cape", City: "Cape Town"},

	// GCP
	"gcp|us-east1":             {Country: "US", State: "South Carolina", City: "Moncks Corner"},
	"gcp|us-east4":             {Country: "US", State: "Virginia", City: "Ashburn"},
	"gcp|us-east5":             {Country: "US", State: "Ohio", City: "Columbus"},
	"gcp|us-central1":          {Country: "US", State: "Iowa", City: "Council Bluffs"},
	"gcp|us-west1":             {Country: "US", State: "Oregon", City: "The Dalles"},
	"gcp|us-west2":             {Country: "US", State: "California", City: "Los Angeles"},
	"gcp|us-west3":             {Country: "US", State: "Utah", City: "Salt Lake City"},
	"gcp|us-west4":             {Country: "US", State: "Nevada", City: "Las Vegas"},
	"gcp|northamerica-northeast1": {Country: "CA", State: "Quebec", City: "Montreal"},
	"gcp|northamerica-northeast2": {Country: "CA", State: "Ontario", City: "Toronto"},
	"gcp|europe-west1":         {Country: "BE", State: "Hainaut", City: "St. Ghislain"},
	"gcp|europe-west2":         {Country: "GB", State: "England", City: "London"},
	"gcp|europe-west3":         {Country: "DE", State: "Hesse", City: "Frankfurt"},
	"gcp|europe-west4":         {Country: "NL", State: "Groningen", City: "Eemshaven"},
	"gcp|europe-west6":         {Country: "CH", State: "Zurich", City: "Zurich"},
	"gcp|europe-west8":         {Country: "IT", State: "Lombardy", City: "Milan"},
	"gcp|europe-west9":         {Country: "FR", State: "Ile-de-France", City: "Paris"},
	"gcp|europe-central2":      {Country: "PL", State: "Masovia", City: "Warsaw"},
	"gcp|europe-north1":        {Country: "FI", State: "Kymenlaakso", City: "Hamina"},
	"gcp|europe-southwest1":    {Country: "ES", State: "Madrid", City: "Madrid"},
	"gcp|asia-east1":           {Country: "TW", State: "Changhua", City: "Changhua"},
	"gcp|asia-east2":           {Country: "HK", State: "", City: "Hong Kong"},
	"gcp|asia-northeast1":      {Country: "JP", State: "Tokyo", City: "Tokyo"},
	"gcp|asia-northeast2":      {Country: "JP", State: "Osaka", City: "Osaka"},
	"gcp|asia-northeast3":      {Country: "KR", State: "Seoul", City: "Seoul"},
	"gcp|asia-southeast1":      {Country: "SG", State: "", City: "Singapore"},
	"gcp|asia-southeast2":      {Country: "ID", State: "Jakarta", City: "Jakarta"},
	"gcp|asia-south1":          {Country: "IN", State: "Maharashtra", City: "Mumbai"},
	"gcp|asia-south2":          {Country: "IN", State: "Delhi", City: "Delhi"},
	"gcp|australia-southeast1": {Country: "AU", State: "New South Wales", City: "Sydney"},
	"gcp|australia-southeast2": {Country: "AU", State: "Victoria", City: "Melbourne"},
	"gcp|southamerica-east1":   {Country: "BR", State: "Sao Paulo", City: "Sao Paulo"},
	"gcp|southamerica-west1":   {Country: "CL", State: "Santiago", City: "Santiago"},
	"gcp|me-central1":          {Country: "QA", State: "Doha", City: "Doha"},
	"gcp|me-west1":             {Country: "IL", State: "Tel Aviv", City: "Tel Aviv"},
	"gcp|africa-south1":        {Country: "ZA", State: "Gauteng", City: "Johannesburg"},
}
