package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"

	"geoip-builder/internal/consensus"
	"geoip-builder/internal/enrich"
	"geoip-builder/internal/geozip"
	"geoip-builder/internal/output"

	"github.com/oschwald/maxminddb-golang"
)

type geozipValidator struct{}

func (geozipValidator) InCountryBBox(country string, lat, lon float64) (bool, bool) {
	return geozip.InCountryBBox(country, lat, lon)
}

func (geozipValidator) IsForeignCityMismatch(country, city string, lat, lon float64, hasCoords bool) bool {
	return geozip.IsForeignCityMismatch(country, city, lat, lon, hasCoords)
}

type row struct {
	StartIP    string
	Matched    string
	Country    string
	Registry   string
	State      string
	GeonameID  string
	City       string
	Postal     string
	Lat        string
	Lon        string
	Confidence int
}

type stats struct {
	Rows                int
	Country             int
	City                int
	Postal              int
	Geoname             int
	RegistryDiff        int
	LowConfidence       int
	BadArtifacts        int
	CoordsOutOfCountry  int
	CityCountryMismatch int
	MismatchSamples     []string
	ConfidenceSum       int
	ByCountry           map[string]int
}

type comparison struct {
	Common              int
	Added               int
	Removed             int
	CountryChanged      int
	CityChanged         int
	CountryRegressions  int
	CityRegressions     int
	PostalRegressions   int
	GeonameRegressions  int
	ConfidenceDrop10    int
	ConfidenceImprove10 int
}

func main() {
	currentPath := flag.String("current", "release/geo.csv", "current release CSV")
	previousPath := flag.String("previous", "release/geo.previous.csv", "previous release CSV")
	mmdbPath := flag.String("mmdb", "release/geo.mmdb", "current release MMDB")
	citiesPath := flag.String("cities", "data/cities1000.txt", "optional GeoNames cities1000.txt for country/city validation")
	atlasPath := flag.String("atlas", "data/ripe-atlas-probes.json", "optional RIPE Atlas probes JSON for ground-truth accuracy benchmark")
	reportPath := flag.String("report", "release/geo-quality-report.txt", "report path")
	strict := flag.Bool("strict", false, "exit non-zero on quality regressions")
	flag.Parse()

	if fileExists(*citiesPath) {
		if err := geozip.LoadGazetteerFile(*citiesPath); err == nil {
			consensus.SetGeoValidator(geozipValidator{})
		}
	}

	curStats, sampleIPs, err := scanCSV(*currentPath, true)
	if err != nil {
		log.Fatalf("scan current csv: %v", err)
	}

	var prevStats stats
	var cmp comparison
	if fileExists(*previousPath) {
		prevStats, _, err = scanCSV(*previousPath, false)
		if err != nil {
			log.Fatalf("scan previous csv: %v", err)
		}
		cmp, err = compareStreaming(*previousPath, *currentPath)
		if err != nil {
			log.Fatalf("compare csvs: %v", err)
		}
	}

	mmdbOK, mmdbMsg := smokeMMDB(*mmdbPath, sampleIPs)
	atlasReport := benchmarkRIPEAtlas(*mmdbPath, *atlasPath)
	report := renderReport(*currentPath, *previousPath, *mmdbPath, curStats, prevStats, cmp, mmdbOK, mmdbMsg, atlasReport)
	if err := os.WriteFile(*reportPath, []byte(report), 0644); err != nil {
		log.Fatalf("write report: %v", err)
	}
	fmt.Print(report)

	if !mmdbOK {
		os.Exit(1)
	}
	if *strict && hasRegression(curStats, prevStats, cmp) {
		os.Exit(2)
	}
}

type csvCursor struct {
	file *os.File
	r    *csv.Reader
	idx  map[string]int
}

func openCSVCursor(path string) (*csvCursor, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		f.Close()
		return nil, err
	}
	idx := make(map[string]int, len(header))
	for i, h := range header {
		idx[h] = i
	}
	return &csvCursor{file: f, r: r, idx: idx}, nil
}

func (c *csvCursor) Close() {
	if c != nil && c.file != nil {
		_ = c.file.Close()
	}
}

func (c *csvCursor) Next() (row, bool, error) {
	for {
		rec, err := c.r.Read()
		if err != nil {
			if err == io.EOF {
				return row{}, false, nil
			}
			return row{}, false, err
		}
		get := func(name string) string {
			i, ok := c.idx[name]
			if !ok || i >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[i])
		}
		prefix := get("matched_prefix")
		if prefix == "" {
			continue
		}
		conf, _ := strconv.Atoi(get("confidence"))
		return row{
			StartIP:    get("start_ip"),
			Matched:    prefix,
			Country:    get("country_code"),
			Registry:   get("registry_country_code"),
			State:      get("subdivision_name"),
			GeonameID:  get("city_geoname_id"),
			City:       get("city_name"),
			Postal:     get("postal_code"),
			Lat:        get("latitude"),
			Lon:        get("longitude"),
			Confidence: conf,
		}, true, nil
	}
}

// scanCSV streams a release CSV in O(1) memory, computing all coverage and
// consistency statistics without loading the full file into RAM.
func scanCSV(path string, checkConsistency bool) (stats, []string, error) {
	cur, err := openCSVCursor(path)
	if err != nil {
		return stats{}, nil, err
	}
	defer cur.Close()

	s := stats{ByCountry: make(map[string]int)}
	samples := make([]string, 0, 25)
	for {
		r, ok, err := cur.Next()
		if err != nil {
			return s, samples, err
		}
		if !ok {
			break
		}
		s.Rows++
		if r.Country != "" {
			s.Country++
			s.ByCountry[r.Country]++
		}
		if r.City != "" {
			s.City++
		}
		if r.Postal != "" {
			s.Postal++
		}
		if r.GeonameID != "" {
			s.Geoname++
		}
		if r.Registry != "" && r.Country != "" && r.Registry != r.Country {
			s.RegistryDiff++
		}
		if r.Confidence < 70 {
			s.LowConfidence++
		}
		if hasBadArtifact(r.City) || hasBadArtifact(r.State) {
			s.BadArtifacts++
		}
		if checkConsistency {
			lat, errLat := strconv.ParseFloat(r.Lat, 64)
			lon, errLon := strconv.ParseFloat(r.Lon, 64)
			hasCoords := errLat == nil && errLon == nil && (lat != 0 || lon != 0)
			if hasCoords && r.Country != "" && !consensus.InCountryBBox(r.Country, lat, lon) {
				s.CoordsOutOfCountry++
				if len(s.MismatchSamples) < 10 {
					s.MismatchSamples = append(s.MismatchSamples,
						fmt.Sprintf("%s: country=%s city=%q coords=(%s,%s) [coords outside country]",
							r.Matched, r.Country, r.City, r.Lat, r.Lon))
				}
			}
			if r.Country != "" && r.City != "" && geozip.IsForeignCityMismatch(r.Country, r.City, lat, lon, hasCoords) {
				s.CityCountryMismatch++
				if len(s.MismatchSamples) < 10 {
					s.MismatchSamples = append(s.MismatchSamples,
						fmt.Sprintf("%s: country=%s city=%q coords=(%s,%s) [foreign city mismatch]",
							r.Matched, r.Country, r.City, r.Lat, r.Lon))
				}
			}
			if len(samples) < 25 && r.StartIP != "" {
				if addr, err := netip.ParseAddr(r.StartIP); err == nil && addr.Is4() && !enrich.IsBogon(addr) {
					samples = append(samples, r.StartIP)
				}
			}
		}
		s.ConfidenceSum += r.Confidence
	}
	return s, samples, nil
}

// compareStreaming compares two sorted release CSVs in O(1) memory via a
// two-cursor merge scan over matched_prefix.
func compareStreaming(prevPath, curPath string) (comparison, error) {
	pCur, err := openCSVCursor(prevPath)
	if err != nil {
		return comparison{}, err
	}
	defer pCur.Close()
	nCur, err := openCSVCursor(curPath)
	if err != nil {
		return comparison{}, err
	}
	defer nCur.Close()

	var c comparison
	o, okO, err := pCur.Next()
	if err != nil {
		return c, err
	}
	n, okN, err := nCur.Next()
	if err != nil {
		return c, err
	}

	for okO && okN {
		switch {
		case o.Matched == n.Matched:
			c.Common++
			if o.Country != n.Country {
				c.CountryChanged++
			}
			if o.City != n.City {
				c.CityChanged++
			}
			if o.Country != "" && n.Country == "" {
				c.CountryRegressions++
			}
			if o.City != "" && n.City == "" {
				c.CityRegressions++
			}
			if o.Postal != "" && n.Postal == "" {
				c.PostalRegressions++
			}
			if o.GeonameID != "" && n.GeonameID == "" {
				c.GeonameRegressions++
			}
			if o.Confidence-n.Confidence >= 10 {
				c.ConfidenceDrop10++
			}
			if n.Confidence-o.Confidence >= 10 {
				c.ConfidenceImprove10++
			}
			o, okO, err = pCur.Next()
			if err != nil {
				return c, err
			}
			n, okN, err = nCur.Next()
			if err != nil {
				return c, err
			}
		case o.Matched < n.Matched:
			c.Removed++
			o, okO, err = pCur.Next()
			if err != nil {
				return c, err
			}
		default:
			c.Added++
			n, okN, err = nCur.Next()
			if err != nil {
				return c, err
			}
		}
	}
	for okO {
		c.Removed++
		o, okO, err = pCur.Next()
		if err != nil {
			return c, err
		}
	}
	for okN {
		c.Added++
		n, okN, err = nCur.Next()
		if err != nil {
			return c, err
		}
	}
	return c, nil
}

func smokeMMDB(path string, sampleIPs []string) (bool, string) {
	db, err := maxminddb.Open(path)
	if err != nil {
		return false, err.Error()
	}
	defer db.Close()

	checked := 0
	for _, ipStr := range sampleIPs {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		var out map[string]any
		if err := db.Lookup(ip, &out); err != nil {
			return false, fmt.Sprintf("lookup %s: %v", ip, err)
		}
		if len(out) == 0 {
			return false, fmt.Sprintf("lookup %s returned empty record", ip)
		}
		loc, ok := out["location"].(map[string]any)
		if !ok || len(loc) == 0 {
			return false, fmt.Sprintf("lookup %s has no location map", ip)
		}
		checked++
	}
	return checked > 0, fmt.Sprintf("MMDB smoke lookup OK (%d sample IPs)", checked)
}

func renderReport(curPath, prevPath, mmdbPath string, cur, prev stats, cmp comparison, mmdbOK bool, mmdbMsg, atlasReport string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Geo quality report\n")
	fmt.Fprintf(&b, "Current CSV: %s\n", curPath)
	fmt.Fprintf(&b, "Previous CSV: %s\n", prevPath)
	fmt.Fprintf(&b, "MMDB: %s\n\n", mmdbPath)

	fmt.Fprintf(&b, "Current coverage\n")
	fmt.Fprintf(&b, "- records: %d\n", cur.Rows)
	fmt.Fprintf(&b, "- country filled: %d (%.2f%%)\n", cur.Country, pct(cur.Country, cur.Rows))
	fmt.Fprintf(&b, "- city filled: %d (%.2f%%)\n", cur.City, pct(cur.City, cur.Rows))
	fmt.Fprintf(&b, "- postal filled: %d (%.2f%%)\n", cur.Postal, pct(cur.Postal, cur.Rows))
	fmt.Fprintf(&b, "- city_geoname_id filled: %d (%.2f%%)\n", cur.Geoname, pct(cur.Geoname, cur.Rows))
	fmt.Fprintf(&b, "- registry != geo country: %d (%.2f%%)\n", cur.RegistryDiff, pct(cur.RegistryDiff, cur.Rows))
	fmt.Fprintf(&b, "- low confidence <70: %d (%.2f%%)\n", cur.LowConfidence, pct(cur.LowConfidence, cur.Rows))
	fmt.Fprintf(&b, "- suspicious text artifacts: %d\n", cur.BadArtifacts)
	fmt.Fprintf(&b, "- coords outside country bbox: %d\n", cur.CoordsOutOfCountry)
	fmt.Fprintf(&b, "- city/country mismatches: %d\n", cur.CityCountryMismatch)
	fmt.Fprintf(&b, "- average confidence: %.2f\n\n", avgConfidence(cur))
	if len(cur.MismatchSamples) > 0 {
		fmt.Fprintf(&b, "Consistency samples (up to 10)\n")
		for _, sample := range cur.MismatchSamples {
			fmt.Fprintf(&b, "- %s\n", sample)
		}
		fmt.Fprintf(&b, "\n")
	}

	if prev.Rows == 0 {
		fmt.Fprintf(&b, "Comparison\n")
		fmt.Fprintf(&b, "- previous release CSV not found; this run becomes the first baseline\n\n")
	} else {
		fmt.Fprintf(&b, "Comparison with previous release\n")
		fmt.Fprintf(&b, "- common prefixes: %d\n", cmp.Common)
		fmt.Fprintf(&b, "- added prefixes: %d\n", cmp.Added)
		fmt.Fprintf(&b, "- removed prefixes: %d\n", cmp.Removed)
		fmt.Fprintf(&b, "- country changes: %d\n", cmp.CountryChanged)
		fmt.Fprintf(&b, "- city changes: %d\n", cmp.CityChanged)
		fmt.Fprintf(&b, "- country filled -> empty: %d\n", cmp.CountryRegressions)
		fmt.Fprintf(&b, "- city filled -> empty: %d\n", cmp.CityRegressions)
		fmt.Fprintf(&b, "- postal filled -> empty: %d\n", cmp.PostalRegressions)
		fmt.Fprintf(&b, "- geoname filled -> empty: %d\n", cmp.GeonameRegressions)
		fmt.Fprintf(&b, "- confidence drops >=10: %d\n", cmp.ConfidenceDrop10)
		fmt.Fprintf(&b, "- confidence improvements >=10: %d\n\n", cmp.ConfidenceImprove10)
	}

	status := "OK"
	if !mmdbOK {
		status = "FAIL"
	}
	fmt.Fprintf(&b, "MMDB smoke test\n")
	fmt.Fprintf(&b, "- %s: %s\n\n", status, mmdbMsg)

	if atlasReport != "" {
		fmt.Fprintf(&b, "%s\n", atlasReport)
	}

	fmt.Fprintf(&b, "Interpretation\n")
	fmt.Fprintf(&b, "- better: more city/postal/geoname coverage, fewer low-confidence records, fewer empty regressions\n")
	fmt.Fprintf(&b, "- suspicious: many country/city changes at once, added / removed prefixes far above source update size, artifacts > 0\n")
	fmt.Fprintf(&b, "- expected: some city changes when geofeeds or donor monthly releases update\n")
	return b.String()
}

func hasRegression(cur, prev stats, cmp comparison) bool {
	if cur.BadArtifacts > 0 || cur.CityCountryMismatch > 0 || cur.CoordsOutOfCountry > 0 {
		return true
	}
	if prev.Rows == 0 {
		return false
	}
	if cur.Rows < int(float64(prev.Rows)*0.95) {
		return true
	}
	if cur.City < int(float64(prev.City)*0.95) {
		return true
	}
	if cur.Geoname < int(float64(prev.Geoname)*0.90) {
		return true
	}
	if cmp.CountryRegressions > maxInt(100, cmp.Common/1000) {
		return true
	}
	if cmp.CityRegressions > maxInt(1000, cmp.Common/100) {
		return true
	}
	if cmp.ConfidenceDrop10 > maxInt(1000, cmp.Common/100) {
		return true
	}
	return false
}

func hasBadArtifact(s string) bool {
	return output.HasTextArtifact(output.RepairMojibake(s))
}

func avgConfidence(s stats) float64 {
	if s.Rows == 0 {
		return 0
	}
	return float64(s.ConfidenceSum) / float64(s.Rows)
}

func pct(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) * 100 / float64(d)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Size() > 0
}

type atlasProbe struct {
	AddressV4   string  `json:"address_v4"`
	AddressV6   string  `json:"address_v6"`
	CountryCode string  `json:"country_code"`
	Status      any     `json:"status"`
	StatusName  string  `json:"status_name"`
	Latitude    float64 `json:"latitude"`
	Longitude   float64 `json:"longitude"`
	Geometry    struct {
		Coordinates []float64 `json:"coordinates"` // [lon, lat]
	} `json:"geometry"`
}

func (p atlasProbe) coords() (float64, float64, bool) {
	if len(p.Geometry.Coordinates) >= 2 && (p.Geometry.Coordinates[0] != 0 || p.Geometry.Coordinates[1] != 0) {
		return p.Geometry.Coordinates[1], p.Geometry.Coordinates[0], true
	}
	if p.Latitude != 0 || p.Longitude != 0 {
		return p.Latitude, p.Longitude, true
	}
	return 0, 0, false
}

func benchmarkRIPEAtlas(mmdbPath, atlasPath string) string {
	if !fileExists(atlasPath) || !fileExists(mmdbPath) {
		return ""
	}
	raw, err := os.ReadFile(atlasPath)
	if err != nil {
		return ""
	}
	var payload struct {
		Results []atlasProbe `json:"results"` // API format
		Objects []atlasProbe `json:"objects"` // ftp meta-latest dump format
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	probes := payload.Results
	if len(probes) == 0 {
		probes = payload.Objects
	}
	if len(probes) == 0 {
		return ""
	}
	db, err := maxminddb.Open(mmdbPath)
	if err != nil {
		return ""
	}
	defer db.Close()

	type evalStats struct {
		total, countryOK, within50, within100 int
		dists                                 []float64
	}
	eval := func(ipStr, cc string, pLat, pLon float64, hasCoords bool, st *evalStats) {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			return
		}
		var out struct {
			Location struct {
				CountryCode string  `maxminddb:"country_code"`
				Latitude    float64 `maxminddb:"latitude"`
				Longitude   float64 `maxminddb:"longitude"`
			} `maxminddb:"location"`
		}
		if err := db.Lookup(ip, &out); err != nil {
			return
		}
		st.total++
		if strings.EqualFold(out.Location.CountryCode, cc) {
			st.countryOK++
		}
		if hasCoords && (out.Location.Latitude != 0 || out.Location.Longitude != 0) {
			d := haversineKm(pLat, pLon, out.Location.Latitude, out.Location.Longitude)
			st.dists = append(st.dists, d)
			if d <= 50.0 {
				st.within50++
			}
			if d <= 100.0 {
				st.within100++
			}
		}
	}

	var v4, v6 evalStats
	for _, pr := range probes {
		if pr.CountryCode == "" {
			continue
		}
		// In meta-latest, status_name="Connected" marks active probes.
		if pr.StatusName != "" && !strings.EqualFold(pr.StatusName, "Connected") {
			continue
		}
		pLat, pLon, hasCoords := pr.coords()
		if pr.AddressV4 != "" {
			eval(pr.AddressV4, pr.CountryCode, pLat, pLon, hasCoords, &v4)
		}
		if pr.AddressV6 != "" {
			eval(pr.AddressV6, pr.CountryCode, pLat, pLon, hasCoords, &v6)
		}
	}
	if v4.total == 0 && v6.total == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "RIPE Atlas ground-truth benchmark\n")
	writeStats := func(label string, st *evalStats) {
		if st.total == 0 {
			return
		}
		sort.Float64s(st.dists)
		fmt.Fprintf(&b, "- %s probes evaluated: %d | country accuracy: %d/%d (%.2f%%)\n",
			label, st.total, st.countryOK, st.total, pct(st.countryOK, st.total))
		if len(st.dists) > 0 {
			median := st.dists[len(st.dists)/2]
			p90 := st.dists[int(float64(len(st.dists)-1)*0.90)]
			fmt.Fprintf(&b, "  within 50 km: %.2f%% | within 100 km: %.2f%% | median: %.1f km | p90: %.1f km\n",
				pct(st.within50, len(st.dists)), pct(st.within100, len(st.dists)), median, p90)
		}
	}
	writeStats("IPv4", &v4)
	writeStats("IPv6", &v6)
	return b.String()
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	rad := func(d float64) float64 { return d * math.Pi / 180.0 }
	dLat := rad(lat2 - lat1)
	dLon := rad(lon2 - lon1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rad(lat1))*math.Cos(rad(lat2))*math.Sin(dLon/2)*math.Sin(dLon/2)
	rem := 1 - a
	if rem < 0 {
		rem = 0
	}
	return 2 * R * math.Atan2(math.Sqrt(a), math.Sqrt(rem))
}
