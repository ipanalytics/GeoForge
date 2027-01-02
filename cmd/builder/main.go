// Package main is the GeoForge builder entry point.
//
// Pipeline per IP block:
//  1. Read DB-IP CIDR from CSV (the seed — defines what blocks exist)
//  2. Pull candidate records from MaxMind, IP2Location, and Sypex (CIS only)
//  3. Run them through consensus.MergeCandidates — pre-validate, cluster, merge
//  4. Align coordinates with GeoNames when a credible public place match exists
//  5. Bidirectional ZIP enrichment (city↔postal)
//  6. Apply output normalisation (round coords, clean state/city, dedup)
//  7. Compute timezone from final coordinates
//  8. Write to MMDB / CSV
package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ip2location/ip2location-go/v9"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/night-codes/go-sypexgeo"
	"github.com/oschwald/maxminddb-golang"
	"github.com/ringsaturn/tzf"
	"go4.org/netipx"

	"geoip-builder/internal/consensus"
	"geoip-builder/internal/enrich"
	"geoip-builder/internal/geofeed"
	"geoip-builder/internal/geozip"
	"geoip-builder/internal/output"
	"geoip-builder/internal/refdata"
	"geoip-builder/internal/rirstats"
)

const (
	OutputMMDB = true
	OutputFile = "geo" // produces geo.mmdb / geo.csv
	DataDir    = "data"
	ReleaseDir = "release"

	// MinConfidenceToWrite — records below this are dropped silently.
	// 0 writes every merged record. Confidence remains available for run stats
	// and the output schema.
	MinConfidenceToWrite = 0
)

// ANSI colour helpers — small enough to keep inline rather than in a package.
const (
	CR  = "\x1b[0m"
	CG  = "\x1b[32m"
	CY  = "\x1b[33m"
	CB  = "\x1b[34m"
	CC  = "\x1b[36m"
	CGY = "\x1b[90m"
	CRD = "\x1b[31m"
	BD  = "\x1b[1m"
)

// maxmindRecord contains only the GeoLite2 fields consumed by the builder.
type maxmindRecord struct {
	City struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"city"`
	Country struct {
		IsoCode string            `maxminddb:"iso_code"`
		Names   map[string]string `maxminddb:"names"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		Names   map[string]string `maxminddb:"names"`
		IsoCode string            `maxminddb:"iso_code"`
	} `maxminddb:"subdivisions"`
	Postal struct {
		Code string `maxminddb:"code"`
	} `maxminddb:"postal"`
	Location struct {
		Latitude  float64 `maxminddb:"latitude"`
		Longitude float64 `maxminddb:"longitude"`
	} `maxminddb:"location"`
	Continent struct {
		Code string `maxminddb:"code"`
	} `maxminddb:"continent"`
}

var tzFinder tzf.F

type geozipValidator struct{}

func (geozipValidator) InCountryBBox(country string, lat, lon float64) (bool, bool) {
	return geozip.InCountryBBox(country, lat, lon)
}

func (geozipValidator) IsForeignCityMismatch(country, city string, lat, lon float64, hasCoords bool) bool {
	return geozip.IsForeignCityMismatch(country, city, lat, lon, hasCoords)
}

func init() {
	var err error
	tzFinder, err = tzf.NewDefaultFinder()
	if err != nil {
		log.Fatal("tzf init failed:", err)
	}
}

func dataPath(filename string) string {
	return filepath.Join(DataDir, filename)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

func p(icon, color, msg string) {
	fmt.Printf("%s%s %s%s\n", color, icon, CR, msg)
}

// stats — global counters surfaced at the end of the run.
var stats struct {
	highConf, modConf, lowConf, snapped, zipFromGN, cityFromZip, cityCountryFixed, coalesced int
}

type ipinfoLiteRecord struct {
	CountryCode string `maxminddb:"country_code"`
}

// asnCountryTracker tracks per-ASN country distribution for non-datacenter,
// non-anycast ASNs so regional ISPs provide a coherent country tie-breaker.
type asnCountryTracker struct {
	counts map[uint32]map[string]int
	totals map[uint32]int
}

func newASNCountryTracker() *asnCountryTracker {
	return &asnCountryTracker{
		counts: make(map[uint32]map[string]int),
		totals: make(map[uint32]int),
	}
}

func (t *asnCountryTracker) Record(asn uint32, country string, netInfo enrich.NetworkInfo, confidence int) {
	if asn == 0 || country == "" || confidence < 75 || netInfo.IsDatacenter || netInfo.IsAnycast {
		return
	}
	m := t.counts[asn]
	if m == nil {
		m = make(map[string]int, 2)
		t.counts[asn] = m
	}
	m[country]++
	t.totals[asn]++
}

func (t *asnCountryTracker) DominantCountry(asn uint32, netInfo enrich.NetworkInfo) string {
	if asn == 0 || netInfo.IsDatacenter || netInfo.IsAnycast {
		return ""
	}
	total := t.totals[asn]
	if total < 20 {
		return ""
	}
	for cc, cnt := range t.counts[asn] {
		if cnt*100 >= total*95 {
			return cc
		}
	}
	return ""
}

func main() {
	outPrefix := flag.String("out-prefix", OutputFile, "output filename prefix inside release/ (e.g. geo or geo.next)")
	ipv4Only := flag.Bool("ipv4-only", false, "skip all IPv6 seed blocks (builds smaller IPv4-only MMDB/CSV)")
	flag.Parse()

	startTimer := time.Now()

	fmt.Printf("\n%s%s+--------------------------------------------------------------+%s\n", BD, CB, CR)
	fmt.Printf("%s%s|                         GeoForge                             |%s\n", BD, CB, CR)
	fmt.Printf("%s%s|        Consensus GeoIP Compiler | Offline | Multi-Source     |%s\n", BD, CB, CR)
	fmt.Printf("%s%s+--------------------------------------------------------------+%s\n\n", BD, CB, CR)

	geozip.SetDataDir(DataDir)

	if err := geozip.LoadGeoNamesZIP(); err != nil {
		p("!", CY, fmt.Sprintf("GeoNames ZIP: %v", err))
		p("i", CGY, "Snapping & ZIP repair will be unavailable")
	}
	if err := geozip.LoadGeoNamesGazetteer(); err != nil {
		p("!", CY, fmt.Sprintf("GeoNames gazetteer: %v", err))
		p("i", CGY, "city_geoname_id will be unavailable")
	}
	if err := geozip.LoadAdmin1Codes(dataPath("admin1CodesASCII.txt")); err == nil {
		p("+", CG, "GeoNames admin1 codes loaded")
	}
	if geozip.IsGazetteerLoaded() || geozip.IsZipIndexLoaded() {
		consensus.SetGeoValidator(geozipValidator{})
	}

	// --- Load all source databases -----------------------------------------

	var sx sypexgeo.SxGEO
	var useSypex bool
	if fileExists(dataPath("SxGeoCity.dat")) {
		sx = sypexgeo.New(dataPath("SxGeoCity.dat"))
		useSypex = true
		p("+", CG, "Sypex Geo loaded (priority for CIS)")
	} else {
		p("!", CY, "SxGeoCity.dat not found -- Sypex disabled")
	}

	var mmDB *maxminddb.Reader
	if fileExists(dataPath("GeoLite2-City.mmdb")) {
		var err error
		mmDB, err = maxminddb.Open(dataPath("GeoLite2-City.mmdb"))
		if err != nil {
			p("x", CRD, fmt.Sprintf("GeoLite2-City: %v", err))
		} else {
			defer mmDB.Close()
			p("+", CG, "MaxMind GeoLite2 loaded")
		}
	}

	var ip2locDB *ip2location.DB
	ip2locPath := ""
	if fileExists(dataPath("IP2LOCATION-LITE-DB11.BIN")) {
		ip2locPath = dataPath("IP2LOCATION-LITE-DB11.BIN")
	} else if fileExists(dataPath("IP2LOCATION-LITE-DB5.BIN")) {
		ip2locPath = dataPath("IP2LOCATION-LITE-DB5.BIN")
	}
	if ip2locPath != "" {
		var err error
		ip2locDB, err = ip2location.OpenDB(ip2locPath)
		if err != nil {
			p("x", CRD, fmt.Sprintf("IP2Location: %v", err))
		} else {
			defer ip2locDB.Close()
			p("+", CG, fmt.Sprintf("IP2Location loaded (%s)", filepath.Base(ip2locPath)))
		}
	}

	var ip2locV6DB *ip2location.DB
	if fileExists(dataPath("IP2LOCATION-LITE-DB11.IPV6.BIN")) {
		var err error
		ip2locV6DB, err = ip2location.OpenDB(dataPath("IP2LOCATION-LITE-DB11.IPV6.BIN"))
		if err != nil {
			p("x", CRD, fmt.Sprintf("IP2Location IPv6: %v", err))
		} else {
			defer ip2locV6DB.Close()
			p("+", CG, "IP2Location IPv6 loaded (IP2LOCATION-LITE-DB11.IPV6.BIN)")
		}
	}

	var ipinfoDB *maxminddb.Reader
	if fileExists(dataPath("ipinfo_lite.mmdb")) {
		var err error
		ipinfoDB, err = maxminddb.Open(dataPath("ipinfo_lite.mmdb"))
		if err != nil {
			p("x", CRD, fmt.Sprintf("IPinfo Lite: %v", err))
		} else {
			defer ipinfoDB.Close()
			p("+", CG, "IPinfo Lite loaded")
		}
	}

	enrichEng := enrich.Load(DataDir)
	defer enrichEng.Close()
	if len(enrichEng.LoadedFeeds) > 0 {
		p("+", CG, fmt.Sprintf("Enrichment loaded: %s", strings.Join(enrichEng.LoadedFeeds, ", ")))
	}

	rirIdx, err := rirstats.LoadDir(dataPath("rir"))
	if err != nil {
		p("!", CY, fmt.Sprintf("RIR delegated stats: %v", err))
	}
	if rirIdx.Loaded() {
		p("+", CG, "RIR delegated stats loaded")
	} else {
		p("!", CY, "RIR delegated stats not found -- registry_country_code falls back to seed country")
	}

	geofeedIdx, err := geofeed.LoadDir(dataPath("geofeeds"))
	if err != nil {
		p("!", CY, fmt.Sprintf("Geofeeds: %v", err))
	}
	if geofeedIdx.Loaded() {
		p("+", CG, "Allowlisted geofeeds loaded")
	}

	dbipPath := dataPath("dbip-city-lite.csv")
	if !fileExists(dbipPath) {
		p("x", CRD, "dbip-city-lite.csv not found -- required base file!")
		os.Exit(1)
	}
	csvFile, err := os.Open(dbipPath)
	if err != nil {
		log.Fatal(err)
	}
	defer csvFile.Close()
	reader := csv.NewReader(csvFile)
	p("+", CG, "DB-IP CSV opened (seed)")

	// --- Output setup ------------------------------------------------------

	if err := os.MkdirAll(ReleaseDir, 0755); err != nil {
		log.Fatal("Cannot create release dir:", err)
	}
	var tree *mmdbwriter.Tree
	var csvOut *csv.Writer
	var csvOutFile *os.File

	fmt.Println()
	if OutputMMDB {
		var err error
		tree, err = mmdbwriter.New(mmdbwriter.Options{
			DatabaseType: "GeoForge-World",
			RecordSize:   32,
		})
		if err != nil {
			log.Fatalf("init MMDB tree: %v", err)
		}
		p(">>", CC, "Output: MMDB")
	}
	csvOutPath := filepath.Join(ReleaseDir, *outPrefix+".csv")
	csvTmpPath := csvOutPath + ".tmp"
	csvOutFile, err = os.Create(csvTmpPath)
	if err != nil {
		log.Fatalf("create CSV: %v", err)
	}
	csvOut = csv.NewWriter(csvOutFile)
	if err := csvOut.Write([]string{"start_ip", "end_ip", "matched_prefix", "continent_code", "continent_name",
		"country_code", "country_name", "registry_country_code", "subdivision_name",
		"city_geoname_id", "city_name", "postal_code", "latitude", "longitude",
		"time_zone", "accuracy_radius_km", "confidence", "source_updated_at",
		"asn", "as_org", "network_type", "cloud_provider",
		"is_datacenter", "is_mobile", "is_vpn", "is_tor", "is_private_relay", "is_anycast", "is_bogon", "is_threat"}); err != nil {
		log.Fatalf("write CSV header: %v", err)
	}
	if !OutputMMDB {
		p(">>", CC, "Output: CSV")
	}

	buildTimestamp := time.Now().UTC().Format(time.RFC3339)

	fmt.Printf("\n%s%s>> Processing networks...%s\n\n", BD, CB, CR)

	linesProcessed, recordsSaved := 0, 0
	lastUpdate := time.Now()
	asnTracker := newASNCountryTracker()

	coalescer := newPrefixCoalescer(func(p netip.Prefix, m consensus.MergedRecord, n enrich.NetworkInfo) {
		saveRecord(tree, csvOut, p, m, n, buildTimestamp)
		recordsSaved++
	})

	mmdbIPv4RootV6 := netip.MustParsePrefix("::/96")

	for {
		record, err := reader.Read()
		if err != nil {
			break
		}
		if len(record) < 8 {
			continue
		}

		startIP, err1 := netip.ParseAddr(record[0])
		endIP, err2 := netip.ParseAddr(record[1])
		if err1 != nil || err2 != nil {
			continue
		}
		if *ipv4Only && startIP.Is6() {
			continue
		}

		country := strings.ToUpper(strings.TrimSpace(record[3]))

		// Build the DB-IP candidate (always available, this is our seed)
		dbipCand := consensus.Candidate{
			Source:  "dbip",
			Country: country,
			State:   record[4],
			City:    record[5],
		}
		dbipLat := toFloat(record[6])
		dbipLon := toFloat(record[7])
		if dbipLat != 0 || dbipLon != 0 {
			dbipCand.Latitude = dbipLat
			dbipCand.Longitude = dbipLon
			dbipCand.HasCoords = true
		}

		ipRange := netipx.IPRangeFrom(startIP, endIP)
		for _, prefix := range ipRange.Prefixes() {

			// CIS IPv4 with Sypex available -> split to /24 for granularity.
			// Other IPv4 blocks: split along more-specific geofeed boundaries,
			// then split large heterogeneous blocks (< /20) if MaxMind/IP2Loc
			// show multiple countries or cities inside the same DB-IP block.
			if prefix.Addr().Is4() && refdata.CISCountries[country] && useSypex {
				for _, sub := range splitTo24(prefix) {
					processBlock(sub, country, dbipCand, mmDB, ip2locDB, ip2locV6DB, ipinfoDB, sx, useSypex, rirIdx, geofeedIdx, enrichEng, asnTracker, coalescer)
				}
			} else if prefix.Addr().Is4() {
				for _, gfSub := range geofeedIdx.SplitPrefix(prefix) {
					for _, sub := range splitIfHeterogeneous(gfSub, mmDB, ip2locDB) {
						processBlock(sub, country, dbipCand, mmDB, ip2locDB, ip2locV6DB, ipinfoDB, sx, useSypex, rirIdx, geofeedIdx, enrichEng, asnTracker, coalescer)
					}
				}
			} else {
				// In MMDB, IPv4 lives under ::/96 in the IPv6 tree. Inserting a
				// broad IPv6 bogon prefix such as ::/3 overwrites all IPv4 data nodes.
				if prefix.Overlaps(mmdbIPv4RootV6) {
					continue
				}
				processBlock(prefix, country, dbipCand, mmDB, ip2locDB, ip2locV6DB, ipinfoDB, sx, useSypex, rirIdx, geofeedIdx, enrichEng, asnTracker, coalescer)
			}
		}

		linesProcessed++
		if time.Since(lastUpdate) > 2*time.Second {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			memUsage := float64(m.Alloc) / 1024 / 1024 / 1024
			fmt.Printf("\r%s  >> Blocks: %s%d%s | Records: %s%d%s | Mem: %s%.2fGB%s | Elapsed: %s%v%s",
				CC, BD, linesProcessed, CR,
				BD, recordsSaved, CR,
				CY, memUsage, CR,
				CGY, time.Since(startTimer).Round(time.Second), CR)
			lastUpdate = time.Now()
		}
	}

	coalescer.Flush()
	stats.coalesced = coalescer.merged

	fmt.Printf("\n\n")
	geozip.ClearZipIndex()
	p("**", CB, "Saving output file...")

	if OutputMMDB {
		outPath := filepath.Join(ReleaseDir, *outPrefix+".mmdb")
		tmpPath := outPath + ".tmp"
		outFile, err := os.Create(tmpPath)
		if err != nil {
			log.Fatalf("create %s: %v", tmpPath, err)
		}
		if _, err := tree.WriteTo(outFile); err != nil {
			outFile.Close()
			os.Remove(tmpPath)
			log.Fatalf("write MMDB %s: %v", tmpPath, err)
		}
		if err := outFile.Sync(); err != nil {
			outFile.Close()
			os.Remove(tmpPath)
			log.Fatalf("sync MMDB %s: %v", tmpPath, err)
		}
		if err := outFile.Close(); err != nil {
			os.Remove(tmpPath)
			log.Fatalf("close MMDB %s: %v", tmpPath, err)
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			os.Remove(tmpPath)
			log.Fatalf("rename %s -> %s: %v", tmpPath, outPath, err)
		}
		info, err := os.Stat(outPath)
		if err != nil {
			log.Fatalf("stat %s: %v", outPath, err)
		}
		size := float64(info.Size()) / 1024 / 1024
		p("+", CG, fmt.Sprintf("MMDB saved: %s (%.1f MB)", outPath, size))
	}
	if csvOut != nil {
		csvOut.Flush()
		if err := csvOut.Error(); err != nil {
			csvOutFile.Close()
			os.Remove(csvTmpPath)
			log.Fatalf("write CSV: %v", err)
		}
		if err := csvOutFile.Sync(); err != nil {
			csvOutFile.Close()
			os.Remove(csvTmpPath)
			log.Fatalf("sync CSV: %v", err)
		}
		if err := csvOutFile.Close(); err != nil {
			os.Remove(csvTmpPath)
			log.Fatalf("close CSV: %v", err)
		}
		if err := os.Rename(csvTmpPath, csvOutPath); err != nil {
			os.Remove(csvTmpPath)
			log.Fatalf("rename CSV %s -> %s: %v", csvTmpPath, csvOutPath, err)
		}
		p("+", CG, fmt.Sprintf("CSV saved: %s", csvOutPath))
	}

	elapsed := time.Since(startTimer).Round(time.Second)
	fmt.Printf("\n%s%s+--------------------------------------------------------------+%s\n", BD, CG, CR)
	fmt.Printf("%s%s|  DONE!                                                       |%s\n", BD, CG, CR)
	fmt.Printf("%s%s|     DB-IP blocks:        %-34d  |%s\n", BD, CG, linesProcessed, CR)
	fmt.Printf("%s%s|     Records saved:       %-34d  |%s\n", BD, CG, recordsSaved, CR)
	fmt.Printf("%s%s|     Confidence >= 75:    %-34d  |%s\n", BD, CG, stats.highConf, CR)
	fmt.Printf("%s%s|     Confidence 50-74:    %-34d  |%s\n", BD, CG, stats.modConf, CR)
	fmt.Printf("%s%s|     Confidence < 50:     %-34d  |%s\n", BD, CG, stats.lowConf, CR)
	fmt.Printf("%s%s|     Coords snapped:      %-34d  |%s\n", BD, CG, stats.snapped, CR)
	fmt.Printf("%s%s|     ZIPs from GeoNames:  %-34d  |%s\n", BD, CG, stats.zipFromGN, CR)
	fmt.Printf("%s%s|     City from ZIP:       %-34d  |%s\n", BD, CG, stats.cityFromZip, CR)
	fmt.Printf("%s%s|     City/Country fixed:  %-34d  |%s\n", BD, CG, stats.cityCountryFixed, CR)
	fmt.Printf("%s%s|     Prefixes coalesced:  %-34d  |%s\n", BD, CG, stats.coalesced, CR)
	fmt.Printf("%s%s|     Time:                %-34v  |%s\n", BD, CG, elapsed, CR)
	fmt.Printf("%s%s+--------------------------------------------------------------+%s\n\n", BD, CG, CR)
}

// processBlock builds candidates for one IP prefix, runs the consensus engine,
// and pushes the finalized record into the prefix coalescer.
func processBlock(prefix netip.Prefix, country string, dbipCand consensus.Candidate,
	mmDB *maxminddb.Reader, ip2locDB *ip2location.DB, ip2locV6DB *ip2location.DB,
	ipinfoDB *maxminddb.Reader,
	sx sypexgeo.SxGEO, useSypex bool,
	rirIdx *rirstats.Index, geofeedIdx *geofeed.Index,
	enrichEng *enrich.Engine, asnTracker *asnCountryTracker, coalescer *prefixCoalescer) {

	probe := probeAddr(prefix)
	ipStr := probe.String()
	var netIP net.IP
	if probe.Is4() {
		ip4 := probe.As4()
		netIP = net.IP(ip4[:])
	} else {
		ip6 := probe.As16()
		netIP = net.IP(ip6[:])
	}
	candidates := make([]consensus.Candidate, 1, 7)
	candidates[0] = dbipCand

	netInfo := enrichEng.Lookup(probe)

	if geofeedIdx != nil {
		if gf := geofeedIdx.Lookup(prefix); gf != nil {
			src := "geofeed-public"
			if gf.Verified {
				src = "geofeed-verified"
			}
			candidates = append(candidates, consensus.Candidate{
				Source:  src,
				Country: gf.Country,
				State:   gf.State,
				City:    gf.City,
				Postal:  gf.Postal,
				Trust:   100,
			})
		}
	}

	// Cloud provider region geo (AWS/GCP) acts as an authoritative geofeed signal.
	if netInfo.CloudProvider != "" && netInfo.CloudRegion != "" {
		if cg, ok := enrich.CloudRegionGeo(netInfo.CloudProvider, netInfo.CloudRegion); ok {
			candidates = append(candidates, consensus.Candidate{
				Source:  "geofeed-verified",
				Country: cg.Country,
				State:   cg.State,
				City:    cg.City,
				Trust:   100,
			})
		}
	}

	// IPinfo Lite (daily country vote)
	if ipinfoDB != nil && netIP != nil {
		var rec ipinfoLiteRecord
		if err := ipinfoDB.Lookup(netIP, &rec); err == nil {
			if cc := strings.ToUpper(strings.TrimSpace(rec.CountryCode)); len(cc) == 2 {
				candidates = append(candidates, consensus.Candidate{
					Source:  "ipinfo",
					Country: cc,
				})
			}
		}
	}

	// Regional ISP ASN country coherence hint
	if asnTracker != nil {
		if domCC := asnTracker.DominantCountry(netInfo.ASN, netInfo); domCC != "" {
			candidates = append(candidates, consensus.Candidate{
				Source:  "asn-hint",
				Country: domCC,
			})
		}
	}

	// MaxMind — preserve MaxMind's own country code without stamping DB-IP's
	// country onto records that lack one.
	if mmDB != nil && netIP != nil {
		var rec maxmindRecord
		if err := mmDB.Lookup(netIP, &rec); err == nil {
			c := consensus.Candidate{
				Source:  "maxmind",
				Country: strings.ToUpper(strings.TrimSpace(rec.Country.IsoCode)),
				City:    rec.City.Names["en"],
				CityRu:  rec.City.Names["ru"],
				Postal:  rec.Postal.Code,
			}
			if len(rec.Subdivisions) > 0 {
				c.State = rec.Subdivisions[0].Names["en"]
			}
			if rec.Location.Latitude != 0 || rec.Location.Longitude != 0 {
				c.Latitude = rec.Location.Latitude
				c.Longitude = rec.Location.Longitude
				c.HasCoords = true
			}
			if c.Country != "" || c.City != "" || c.Postal != "" || c.HasCoords {
				candidates = append(candidates, c)
			}
		}
	}

	// IP2Location (IPv4 DB11/DB5 or IPv6 DB11)
	activeIP2Loc := ip2locDB
	if probe.Is6() {
		activeIP2Loc = ip2locV6DB
	}
	if activeIP2Loc != nil {
		if res, err := activeIP2Loc.Get_all(ipStr); err == nil {
			cc := strings.ToUpper(strings.TrimSpace(res.Country_short))
			if cc == "-" {
				cc = ""
			}
			c := consensus.Candidate{
				Source:  "ip2loc",
				Country: cc,
				City:    res.City,
				State:   res.Region,
				Postal:  res.Zipcode,
			}
			if res.Latitude != 0 || res.Longitude != 0 {
				c.Latitude = float64(res.Latitude)
				c.Longitude = float64(res.Longitude)
				c.HasCoords = true
			}
			if c.Country != "" || c.City != "" || c.Postal != "" || c.HasCoords {
				candidates = append(candidates, c)
			}
		}
	}

	// Sypex (IPv4 CIS if seed or any other source indicates a CIS country)
	if useSypex && probe.Is4() && (refdata.CISCountries[country] || hasCISCandidate(candidates)) {
		if info, err := sx.GetCityFull(ipStr); err == nil {
			c := consensus.Candidate{Source: "sypex"}
			if cMap, ok := info["country"].(map[string]interface{}); ok {
				if iso, ok := cMap["iso"].(string); ok && iso != "" {
					c.Country = strings.ToUpper(strings.TrimSpace(iso))
				}
			}
			if cityMap, ok := info["city"].(map[string]interface{}); ok {
				if name, ok := cityMap["name_en"].(string); ok {
					c.City = name
				}
				if name, ok := cityMap["name_ru"].(string); ok {
					c.CityRu = name
				}
				lat, _ := cityMap["lat"].(float64)
				lon, _ := cityMap["lon"].(float64)
				if lat != 0 || lon != 0 {
					c.Latitude = lat
					c.Longitude = lon
					c.HasCoords = true
				}
			}
			if regMap, ok := info["region"].(map[string]interface{}); ok {
				if name, ok := regMap["name_en"].(string); ok {
					c.State = name
				}
			}
			if c.Country != "" && (c.City != "" || c.CityRu != "" || c.HasCoords) {
				candidates = append(candidates, c)
			}
		}
	}

	// === Run consensus ===
	merged := consensus.MergeCandidates(candidates, country)
	finalCountry := strings.ToUpper(strings.TrimSpace(merged.Country))
	if finalCountry == "" {
		finalCountry = country
		merged.Country = finalCountry
	}
	merged.RegistryCountry = country
	if rirIdx != nil {
		if cc := rirIdx.Country(probe); cc != "" {
			merged.RegistryCountry = cc
		}
	}

	// === Final country-city-coords consistency guard ===
	// Even if every input source carried an upstream contradiction (e.g.
	// country=DE with city=London), strip the contradictory city/coords
	// rather than emitting an impossible country/city pair.
	if merged.City != "" && geozip.IsForeignCityMismatch(finalCountry, merged.City, merged.Latitude, merged.Longitude, merged.HasCoords()) {
		merged.City = ""
		merged.CityRu = ""
		merged.State = ""
		merged.Postal = ""
		if merged.HasCoords() && !consensus.InCountryBBox(finalCountry, merged.Latitude, merged.Longitude) {
			merged.Latitude = 0
			merged.Longitude = 0
		}
		if merged.Confidence > 40 {
			merged.Confidence = 40
		}
		stats.cityCountryFixed++
	} else if merged.HasCoords() && !consensus.InCountryBBox(finalCountry, merged.Latitude, merged.Longitude) {
		merged.City = ""
		merged.CityRu = ""
		merged.State = ""
		merged.Postal = ""
		merged.Latitude = 0
		merged.Longitude = 0
		if merged.Confidence > 40 {
			merged.Confidence = 40
		}
		stats.cityCountryFixed++
	}

	// === Coordinate normalization against the public GeoNames reference ===
	// Always use finalCountry (the consensus country), NOT the DB-IP seed country.
	if merged.City != "" && (geozip.IsZipIndexLoaded() || geozip.IsGazetteerLoaded()) {
		if lat, lon, ok := geozip.SnapCoordsToGeoNames(finalCountry, merged.City, merged.State,
			merged.Latitude, merged.Longitude); ok {
			merged.Latitude = lat
			merged.Longitude = lon
			merged.Snapped = true
			consensus.ApplySnapBonus(&merged)
			stats.snapped++
		}
	}

	// === ZIP enrichment from GeoNames ===
	if merged.Postal == "" && merged.City != "" && geozip.IsZipIndexLoaded() {
		if z := geozip.FindZipByCityNear(finalCountry, merged.State, merged.City, merged.Latitude, merged.Longitude); z != "" {
			merged.Postal = z
			merged.Sources = append(merged.Sources, "geonames")
			stats.zipFromGN++
		}
	}

	// === Reverse: city from postal (when MaxMind only gave us the country + ZIP) ===
	if merged.City == "" && merged.Postal != "" && geozip.IsZipIndexLoaded() {
		if entry := geozip.FindCityByPostalNear(finalCountry, merged.Postal, merged.Latitude, merged.Longitude); entry != nil {
			merged.City = entry.City
			if merged.State == "" {
				merged.State = entry.State
			}
			if !merged.HasCoords() {
				merged.Latitude = entry.Latitude
				merged.Longitude = entry.Longitude
				merged.Snapped = true
				consensus.ApplySnapBonus(&merged)
			}
			merged.Sources = append(merged.Sources, "geonames-rev")
			stats.cityFromZip++
		}
	}

	// Anycast prefixes are announced globally; city-level confidence is capped.
	if netInfo.IsAnycast && merged.Confidence > 45 {
		merged.Confidence = 45
	}

	// Record high-confidence non-hosting ASN observations for coherence.
	if asnTracker != nil {
		asnTracker.Record(netInfo.ASN, finalCountry, netInfo, merged.Confidence)
	}

	// Resolve ISO 3166-2 subdivision codes (e.g. "DE-HE") to canonical names
	// when GeoNames admin1CodesASCII.txt is loaded.
	if merged.State != "" {
		if resolved := geozip.LookupAdmin1Name(finalCountry, merged.State); resolved != "" {
			merged.State = resolved
		}
	}

	// === Confidence stats bucket (kept for the run summary, not written) ===
	switch {
	case merged.Confidence >= 75:
		stats.highConf++
	case merged.Confidence >= 50:
		stats.modConf++
	default:
		stats.lowConf++
	}

	// === Emit via coalescer ===
	if merged.Confidence >= MinConfidenceToWrite {
		coalescer.Push(prefix, merged, netInfo)
	}
}

// probeAddr returns a representative IP inside prefix (using .1 instead of .0
// for IPv4 blocks with host bits so network-address gaps do not miss lookups).
func probeAddr(prefix netip.Prefix) netip.Addr {
	prefix = prefix.Masked()
	if prefix.Addr().Is4() && prefix.Bits() <= 30 {
		return prefix.Addr().Next()
	}
	return prefix.Addr()
}

// splitIfHeterogeneous recursively splits large IPv4 DB-IP blocks (< /20) in
// half when MaxMind or IP2Location report different countries or cities at the
// start, middle, and end of the block.
func splitIfHeterogeneous(prefix netip.Prefix, mmDB *maxminddb.Reader, ip2locDB *ip2location.DB) []netip.Prefix {
	if !prefix.Addr().Is4() || prefix.Bits() >= 20 || (mmDB == nil && ip2locDB == nil) {
		return []netip.Prefix{prefix}
	}
	b := prefix.Addr().As4()
	startU := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	size := uint32(1) << (32 - prefix.Bits())
	p1 := uint32ToV4(startU + 1)
	p2 := uint32ToV4(startU + size/2)
	p3 := uint32ToV4(startU + size - 2)

	k1 := sampleGeoKey(p1, mmDB, ip2locDB)
	k2 := sampleGeoKey(p2, mmDB, ip2locDB)
	k3 := sampleGeoKey(p3, mmDB, ip2locDB)
	if k1 == k2 && k2 == k3 {
		return []netip.Prefix{prefix}
	}

	halfBits := prefix.Bits() + 1
	left := netip.PrefixFrom(uint32ToV4(startU), halfBits)
	right := netip.PrefixFrom(uint32ToV4(startU+size/2), halfBits)
	out := splitIfHeterogeneous(left, mmDB, ip2locDB)
	out = append(out, splitIfHeterogeneous(right, mmDB, ip2locDB)...)
	return out
}

func uint32ToV4(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

func sampleGeoKey(addr netip.Addr, mmDB *maxminddb.Reader, ip2locDB *ip2location.DB) string {
	if mmDB != nil {
		b := addr.As4()
		var rec maxmindRecord
		if err := mmDB.Lookup(net.IP(b[:]), &rec); err == nil {
			if rec.Country.IsoCode != "" || rec.City.Names["en"] != "" {
				return rec.Country.IsoCode + "|" + rec.City.Names["en"]
			}
		}
	}
	if ip2locDB != nil {
		if res, err := ip2locDB.Get_all(addr.String()); err == nil {
			if res.Country_short != "" && res.Country_short != "-" {
				return res.Country_short + "|" + res.City
			}
		}
	}
	return ""
}

func hasCISCandidate(candidates []consensus.Candidate) bool {
	for _, c := range candidates {
		if refdata.CISCountries[c.Country] {
			return true
		}
	}
	return false
}

// saveRecord serialises a MergedRecord to MMDB or CSV, applying output-side
// normalisation (coordinate rounding, state/city cleanup, dedup) right before
// the bytes hit disk.
func saveRecord(tree *mmdbwriter.Tree, csvOut *csv.Writer, prefix netip.Prefix, m consensus.MergedRecord, netInfo enrich.NetworkInfo, sourceUpdatedAt string) {
	iso := m.Country
	countryName := refdata.CountryNameMap[iso]
	if countryName == "" {
		countryName = iso
	}
	continentCode := refdata.ContinentMap[iso]
	if continentCode == "" {
		continentCode = "Unknown"
	}
	continent := refdata.ContinentNameMap[continentCode]
	if continent == "" {
		continent = "Unknown"
	}
	// --- OUTPUT NORMALISATION ----------------------------------------------
	// Apply right before the write so all downstream invariants are
	// satisfied at once, regardless of which source ended up as primary.

	// Round lat/lon to 5 decimals (~1.1m) — meaningful precision for IP
	// blocks without preserving unstable sub-meter source noise.
	lat := output.RoundCoord(m.Latitude)
	lon := output.RoundCoord(m.Longitude)

	// Clean state suffixes/prefixes (Horad, Qalasy, -teukbyeolsi, voblasts'),
	// drop the parenthetical neighbourhood from city, and dedup the
	// state==city case (Tokyo/Tokyo, Almaty Qalasy/Almaty, ...).
	stateClean, cityClean := output.DedupeStateCity(m.State, m.City)
	cityRuClean := output.CleanCity(m.CityRu)

	postal := m.Postal
	cityGeonameID := geozip.FindCityGeonameIDNear(iso, cityClean, lat, lon)
	accuracyRadiusKm := accuracyRadius(m, prefix)
	if netInfo.IsMobile && accuracyRadiusKm < 150 {
		accuracyRadiusKm = 150
	}
	if netInfo.IsAnycast && accuracyRadiusKm < 250 {
		accuracyRadiusKm = 250
	}
	registryCountry := m.RegistryCountry
	if registryCountry == "" {
		registryCountry = iso
	}

	// Time zone is derived from the final coordinates selected by the merge step.
	// When no coordinates are known, use the country's canonical timezone for
	// single-timezone countries before falling back to "UTC".
	tzName := "UTC"
	if lat != 0 || lon != 0 {
		if tz := tzFinder.GetTimezoneName(lon, lat); tz != "" {
			tzName = tz
		}
	} else if singleTZ, ok := refdata.SingleTimezoneMap[iso]; ok {
		tzName = singleTZ
	}

	if OutputMMDB {
		ipNet := prefixToIPNet(prefix)
		if ipNet == nil {
			return
		}
		location := mmdbtype.Map{
			"latitude":              mmdbtype.Float64(lat),
			"longitude":             mmdbtype.Float64(lon),
			"time_zone":             mmdbtype.String(tzName),
			"accuracy_radius_km":    mmdbtype.Uint16(uint16(accuracyRadiusKm)),
			"continent_name":        mmdbtype.String(continent),
			"continent_code":        mmdbtype.String(continentCode),
			"country_name":          mmdbtype.String(countryName),
			"country_code":          mmdbtype.String(iso),
			"registry_country_code": mmdbtype.String(registryCountry),
			"subdivision_name":      mmdbtype.String(stateClean),
			"city_name":             mmdbtype.String(cityClean),
			"postal_code":           mmdbtype.String(postal),
		}
		if cityClean != "" || cityRuClean != "" {
			names := mmdbtype.Map{}
			if cityClean != "" {
				names["en"] = mmdbtype.String(cityClean)
			}
			if cityRuClean != "" {
				names["ru"] = mmdbtype.String(cityRuClean)
			}
			location["city_names"] = names
		}
		if cityGeonameID != 0 {
			location["city_geoname_id"] = mmdbtype.Uint32(cityGeonameID)
		}

		network := mmdbtype.Map{
			"is_datacenter":    mmdbtype.Bool(netInfo.IsDatacenter),
			"is_mobile":        mmdbtype.Bool(netInfo.IsMobile),
			"is_vpn":           mmdbtype.Bool(netInfo.IsVPN),
			"is_tor":           mmdbtype.Bool(netInfo.IsTor),
			"is_private_relay": mmdbtype.Bool(netInfo.IsPrivateRelay),
			"is_anycast":       mmdbtype.Bool(netInfo.IsAnycast),
			"is_bogon":         mmdbtype.Bool(netInfo.IsBogon),
			"is_threat":        mmdbtype.Bool(netInfo.IsThreat),
		}
		if netInfo.ASN != 0 {
			network["asn"] = mmdbtype.Uint32(netInfo.ASN)
		}
		if netInfo.ASOrg != "" {
			network["as_org"] = mmdbtype.String(netInfo.ASOrg)
		}
		if netInfo.NetworkType != "" {
			network["network_type"] = mmdbtype.String(netInfo.NetworkType)
		}
		if netInfo.CloudProvider != "" {
			network["cloud_provider"] = mmdbtype.String(netInfo.CloudProvider)
		}

		rec := mmdbtype.Map{
			"matched_prefix":    mmdbtype.String(prefix.String()),
			"confidence":        mmdbtype.Uint16(uint16(m.Confidence)),
			"source_updated_at": mmdbtype.String(sourceUpdatedAt),
			"country_metadata":  cachedCountryMeta(iso, countryName),
			"location":          location,
			"network":           network,
		}
		if err := tree.Insert(ipNet, rec); err != nil {
			log.Printf("mmdb insert %s: %v", prefix, err)
		}
	}
	if csvOut != nil {
		r := netipx.RangeOfPrefix(prefix)
		csvOut.Write([]string{
			r.From().String(), r.To().String(), prefix.String(), continentCode, continent,
			iso, countryName, registryCountry, stateClean,
			formatUint32(cityGeonameID), cityClean, postal,
			strconv.FormatFloat(lat, 'f', output.CoordPrecision, 64),
			strconv.FormatFloat(lon, 'f', output.CoordPrecision, 64),
			tzName, strconv.Itoa(accuracyRadiusKm), strconv.Itoa(m.Confidence),
			sourceUpdatedAt,
			formatUint32(netInfo.ASN), netInfo.ASOrg, netInfo.NetworkType, netInfo.CloudProvider,
			strconv.FormatBool(netInfo.IsDatacenter), strconv.FormatBool(netInfo.IsMobile),
			strconv.FormatBool(netInfo.IsVPN),
			strconv.FormatBool(netInfo.IsTor), strconv.FormatBool(netInfo.IsPrivateRelay),
			strconv.FormatBool(netInfo.IsAnycast), strconv.FormatBool(netInfo.IsBogon),
			strconv.FormatBool(netInfo.IsThreat),
		})
	}
}

var countryMetaCache = make(map[string]mmdbtype.Map, 256)

func cachedCountryMeta(iso, countryName string) mmdbtype.Map {
	if m, ok := countryMetaCache[iso]; ok {
		return m
	}
	m := mmdbtype.Map{
		mmdbtype.String(iso): mmdbtype.Map{
			"country_name":  mmdbtype.String(countryName),
			"calling_code":  mmdbtype.String(refdata.CallingCodeMap[iso]),
			"currency_code": mmdbtype.String(refdata.CurrencyMap[iso]),
			"is_eu_member":  mmdbtype.Bool(refdata.EUMemberMap[iso]),
		},
	}
	countryMetaCache[iso] = m
	return m
}

func prefixToIPNet(prefix netip.Prefix) *net.IPNet {
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if prefix.Addr().Is4() {
		ip4 := prefix.Addr().As4()
		return &net.IPNet{
			IP:   net.IP(ip4[:]),
			Mask: net.CIDRMask(prefix.Bits(), 32),
		}
	}
	ip6 := prefix.Addr().As16()
	return &net.IPNet{
		IP:   net.IP(ip6[:]),
		Mask: net.CIDRMask(prefix.Bits(), 128),
	}
}

func formatUint32(v uint32) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(v), 10)
}

func accuracyRadius(m consensus.MergedRecord, prefix netip.Prefix) int {
	switch {
	case m.Snapped:
		return 20
	case m.Confidence >= 85 && prefix.Bits() >= 24:
		return 25
	case m.Confidence >= 75:
		return 50
	case m.Confidence >= 50:
		return 100
	default:
		return 250
	}
}

// splitTo24 returns the /24 sub-prefixes of a larger v4 prefix (or returns
// the prefix unchanged if it's already /24+ or v6). Used when Sypex is
// available and granularity is desirable for CIS countries.
func splitTo24(p netip.Prefix) []netip.Prefix {
	if p.Addr().Is6() || p.Bits() >= 24 {
		return []netip.Prefix{p}
	}
	count := 1 << (24 - p.Bits())
	startBytes := p.Addr().As4()
	startUint := uint32(startBytes[0])<<24 | uint32(startBytes[1])<<16 |
		uint32(startBytes[2])<<8 | uint32(startBytes[3])
	out := make([]netip.Prefix, 0, count)
	for i := 0; i < count; i++ {
		ipUint := startUint + uint32(i<<8)
		ipBytes := [4]byte{
			byte(ipUint >> 24), byte(ipUint >> 16),
			byte(ipUint >> 8), byte(ipUint),
		}
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(ipBytes), 24))
	}
	return out
}

func toFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}
