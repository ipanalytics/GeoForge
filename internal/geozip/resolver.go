package geozip

import (
	"archive/zip"
	"bufio"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"geoip-builder/internal/output"
	"geoip-builder/internal/strnorm"
)

// The GeoNames postal codes file is loaded into TWO indexes that together
// power three operations:
//
//   1) byCity[country][normalizedCity] -> []*GeoEntry
//        -> "I have a city, find me a ZIP" + coordinate snapping
//   2) byPostal[country][postal] -> *GeoEntry
//        -> "I have a ZIP, find me a city" (reverse lookup)
//
// Storing coordinates in the index is what enables coordinate normalization:
// when a city match is available, final coordinates can be aligned with a
// public GeoNames place record instead of a provider-specific coordinate.

const (
	GeoNamesURL       = "https://download.geonames.org/export/zip/allCountries.zip"
	GeoNamesZip       = "allCountries.zip"
	GeoNamesTxt       = "allCountries.txt"
	GeoNamesCitiesURL = "https://download.geonames.org/export/dump/cities1000.zip"
	GeoNamesCitiesZip = "cities1000.zip"
	GeoNamesCitiesTxt = "cities1000.txt"
	ChunkSize         = 1024 * 1024
)

// ANSI colour helpers used by the progress UI. Kept package-local so the
// resolver does not depend on main; names mirror cmd/builder/main.go for
// progress output consistency.
const (
	CR  = "\x1b[0m"
	CG  = "\x1b[32m"
	CY  = "\x1b[33m"
	CB  = "\x1b[34m"
	CC  = "\x1b[36m"
	CGY = "\x1b[90m"
	BD  = "\x1b[1m"
)

// DataDir is where this package looks for and unpacks the GeoNames archive.
// The default "data" is relative to the working directory of the running
// binary — when the binary is launched from the project root (as `geo.sh`
// does) this resolves to ./data/. Override via SetDataDir if you want to
// stash the GeoNames data elsewhere; the input geo databases (DB-IP,
// MaxMind, etc.) are read from the same path by main.go.
var DataDir = "data"

// SetDataDir lets the caller (main.go) override where geozip looks for the
// allCountries.zip and unpacks it. Must be called before LoadGeoNamesZIP.
func SetDataDir(p string) { DataDir = p }

// Package-local filesystem helpers. Kept here (rather than importing from
// main) so the package is self-contained — geozip is `internal/` so the
// only consumer is main, but a private copy avoids a circular-import
// hazard and lets tests under internal/geozip run in isolation.

func dataPath(filename string) string {
	return filepath.Join(DataDir, filename)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

// haversineKm returns the great-circle distance between two lat/lon points
// in kilometres. A package-local copy: consensus has the same function for
// its proximity scoring, but cross-package sharing of a 12-line hot-loop
// math function loses the inlining win and gains nothing. Keep two copies.
func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0 // Earth radius, km
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := rad(lat2 - lat1)
	dLon := rad(lon2 - lon1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rad(lat1))*math.Cos(rad(lat2))*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	rem := 1 - a
	if rem < 0 {
		rem = 0
	}
	return 2 * R * math.Atan2(math.Sqrt(a), math.Sqrt(rem))
}

// GeoEntry — one row from the GeoNames postal-code dump, augmented with
// normalised city name for fuzzy matching.
type GeoEntry struct {
	Postal    string
	City      string // original case
	CityNorm  string // normalised for matching
	State     string
	StateCode string
	Latitude  float64
	Longitude float64
}

var zipIndex struct {
	sync.RWMutex
	byCity   map[string]map[string][]*GeoEntry // country -> normCity -> entries
	byPostal map[string]map[string]*GeoEntry   // country -> postal -> first entry seen
	loaded   bool
}

type CityIDEntry struct {
	GeonameID  uint32
	Population int64
	Latitude   float64
	Longitude  float64
}

type GlobalCityEntry struct {
	Country    string
	Population int64
	Latitude   float64
	Longitude  float64
}

type countryBBox struct {
	minLat, maxLat float64
	minLon, maxLon float64
	unrestricted   bool // true if longitudinal span covers ~360°
}

var cityIDIndex struct {
	sync.RWMutex
	byCity    map[string]map[string][]CityIDEntry // country -> normCity -> entries (sorted by Population desc)
	globalTop map[string]GlobalCityEntry          // normCity -> highest-pop city worldwide
	bboxes    map[string]countryBBox              // country -> padded geographic bounding box
	loaded    bool
}

func init() {
	zipIndex.byCity = make(map[string]map[string][]*GeoEntry)
	zipIndex.byPostal = make(map[string]map[string]*GeoEntry)
	cityIDIndex.byCity = make(map[string]map[string][]CityIDEntry)
	cityIDIndex.globalTop = make(map[string]GlobalCityEntry)
	cityIDIndex.bboxes = make(map[string]countryBBox)
}

// ----- Public lookup API ---------------------------------------------------

// FindZipByCity returns the best ZIP for (country, state, city). state can be
// empty. Uses normalised matching for dashes, spaces, and transliteration.
func FindZipByCity(country, state, city string) string {
	return FindZipByCityNear(country, state, city, 0, 0)
}

// FindZipByCityNear returns the best ZIP for (country, state, city), using
// optional coordinates (lat, lon) to pick the closest postal code when state
// is empty or uses a different romanisation (e.g. "Bavaria" vs "Bayern").
func FindZipByCityNear(country, state, city string, lat, lon float64) string {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" || city == "" {
		return ""
	}
	entries := lookupCityEntries(country, city)
	if len(entries) == 0 {
		return ""
	}
	hasCoords := lat != 0 || lon != 0

	// If state given, prefer entries from the same state (and nearest if coords exist).
	if state != "" {
		stateNorm := strnorm.NormalizeName(state)
		var best *GeoEntry
		bestDist := math.MaxFloat64
		for _, e := range entries {
			if strnorm.NormalizeName(e.State) != stateNorm {
				continue
			}
			if !hasCoords {
				return e.Postal
			}
			d := haversineKm(lat, lon, e.Latitude, e.Longitude)
			if best == nil || d < bestDist {
				best = e
				bestDist = d
			}
		}
		if best != nil {
			return best.Postal
		}
	}

	if hasCoords {
		var best *GeoEntry
		bestDist := math.MaxFloat64
		for _, e := range entries {
			d := haversineKm(lat, lon, e.Latitude, e.Longitude)
			if best == nil || d < bestDist {
				best = e
				bestDist = d
			}
		}
		if best != nil && bestDist <= 150.0 {
			return best.Postal
		}
	}
	return entries[0].Postal
}

// FindCityByPostal does the reverse — given a known ZIP, return the city/state.
// This is used when a source provides a country and postal code but no city.
func FindCityByPostal(country, postal string) *GeoEntry {
	return FindCityByPostalNear(country, postal, 0, 0)
}

// FindCityByPostalNear looks up a city by postal code in `country`. When
// non-zero coordinates (lat, lon) are supplied, the match is accepted only if
// the postal code's location is within 150 km of (lat, lon), preventing a
// mismatched postal code from injecting a city from across the country.
func FindCityByPostalNear(country, postal string, lat, lon float64) *GeoEntry {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" || postal == "" {
		return nil
	}
	zipIndex.RLock()
	cm, ok := zipIndex.byPostal[country]
	if !ok {
		zipIndex.RUnlock()
		return nil
	}
	e, ok := cm[postal]
	if !ok {
		clean := strnorm.NormalizePostal(country, postal)
		e = cm[clean]
	}
	zipIndex.RUnlock()
	if e == nil {
		return nil
	}
	if (lat != 0 || lon != 0) && (e.Latitude != 0 || e.Longitude != 0) {
		if haversineKm(lat, lon, e.Latitude, e.Longitude) > 150.0 {
			return nil
		}
	}
	return e
}

func FindCityGeonameID(country, city string) uint32 {
	return FindCityGeonameIDNear(country, city, 0, 0)
}

// FindCityGeonameIDNear returns the GeoNames city ID for (country, city),
// using optional coordinates (lat, lon) to disambiguate homonym cities within
// the same country (e.g. Springfield IL vs Springfield MA).
func FindCityGeonameIDNear(country, city string, lat, lon float64) uint32 {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" || city == "" {
		return 0
	}
	entries := lookupGazetteerEntries(country, city)
	if len(entries) == 0 {
		return 0
	}
	if len(entries) == 1 || (lat == 0 && lon == 0) {
		return entries[0].GeonameID
	}
	bestIdx := -1
	bestDist := math.MaxFloat64
	for i, e := range entries {
		d := haversineKm(lat, lon, e.Latitude, e.Longitude)
		if d <= 150.0 && d < bestDist {
			bestDist = d
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return entries[bestIdx].GeonameID
	}
	return entries[0].GeonameID
}

// SnapCoordsToGeoNames returns GeoNames coordinates for a city, but only if
// they're plausibly close to the input coords (within 100 km). This keeps the
// final coordinates aligned with a public place reference when the match is
// credible.
//
// Searches the postal index first (preferring state-matched and nearest
// entries), then falls back to the GeoNames cities1000 gazetteer for countries
// not covered by the postal dump.
//
// If inLat/inLon are zero, we return GeoNames coords unconditionally.
// Returns (lat, lon, ok).
func SnapCoordsToGeoNames(country, city, state string, inLat, inLon float64) (float64, float64, bool) {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" || city == "" {
		return 0, 0, false
	}
	hasInCoords := inLat != 0 || inLon != 0

	if entries := lookupCityEntries(country, city); len(entries) > 0 {
		if lat, lon, ok := pickBestZipCoords(entries, state, inLat, inLon, hasInCoords); ok {
			return lat, lon, true
		}
	}

	// Fallback to cities1000 gazetteer (covers countries missing from postal dump).
	if gEntries := lookupGazetteerEntries(country, city); len(gEntries) > 0 {
		if !hasInCoords {
			return gEntries[0].Latitude, gEntries[0].Longitude, true
		}
		var best CityIDEntry
		bestDist := math.MaxFloat64
		for _, e := range gEntries {
			d := haversineKm(inLat, inLon, e.Latitude, e.Longitude)
			if d < bestDist {
				bestDist = d
				best = e
			}
		}
		if bestDist <= 100.0 {
			return best.Latitude, best.Longitude, true
		}
	}
	return 0, 0, false
}

func pickBestZipCoords(entries []*GeoEntry, state string, inLat, inLon float64, hasInCoords bool) (float64, float64, bool) {
	if !hasInCoords {
		if state != "" {
			stateNorm := strnorm.NormalizeName(state)
			for _, e := range entries {
				if strnorm.NormalizeName(e.State) == stateNorm {
					return e.Latitude, e.Longitude, true
				}
			}
		}
		return entries[0].Latitude, entries[0].Longitude, true
	}

	// Prefer nearest state-matched entry within 100 km.
	if state != "" {
		stateNorm := strnorm.NormalizeName(state)
		var best *GeoEntry
		bestDist := math.MaxFloat64
		for _, e := range entries {
			if strnorm.NormalizeName(e.State) != stateNorm {
				continue
			}
			d := haversineKm(inLat, inLon, e.Latitude, e.Longitude)
			if d <= 100.0 && d < bestDist {
				bestDist = d
				best = e
			}
		}
		if best != nil {
			return best.Latitude, best.Longitude, true
		}
	}

	// Otherwise pick the nearest entry across all entries for this city within 100 km.
	var best *GeoEntry
	bestDist := math.MaxFloat64
	for _, e := range entries {
		d := haversineKm(inLat, inLon, e.Latitude, e.Longitude)
		if d <= 100.0 && d < bestDist {
			bestDist = d
			best = e
		}
	}
	if best != nil {
		return best.Latitude, best.Longitude, true
	}
	return 0, 0, false
}

// InCountryBBox checks whether (lat, lon) lies inside the dynamically computed
// GeoNames bounding box for `country`. Returns (inBox, known); when `known` is
// false, the caller should fall back to static bounding boxes.
func InCountryBBox(country string, lat, lon float64) (bool, bool) {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" {
		return true, false
	}
	cityIDIndex.RLock()
	bb, ok := cityIDIndex.bboxes[country]
	cityIDIndex.RUnlock()
	if !ok {
		return true, false
	}
	if lat < bb.minLat || lat > bb.maxLat {
		return false, true
	}
	if bb.unrestricted {
		return true, true
	}
	if bb.minLon > bb.maxLon {
		return lon >= bb.minLon || lon <= bb.maxLon, true
	}
	return lon >= bb.minLon && lon <= bb.maxLon, true
}

// IsForeignCityMismatch reports whether (country, city) is provably
// inconsistent according to GeoNames — for example country="DE", city="London".
//
// Conservative by design so small local towns missing from GeoNames are NOT
// falsely rejected:
//  1. If `city` exists in `country` (in either cities1000 or postal index):
//     - valid unless `hasCoords` is true AND coords are outside `country`'s
//       bbox AND a matching city in another country is within 100 km of coords
//       (catches homonyms like country="US", city="London", coords=London UK).
//  2. If `city` does NOT exist in `country`:
//     - flagged only when `country` is covered by cities1000 AND `city` is a
//       known city in a DIFFERENT country (population >= 50,000, or within
//       100 km of the provided coordinates with population >= 10,000).
func IsForeignCityMismatch(country, city string, lat, lon float64, hasCoords bool) bool {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" || city == "" {
		return false
	}
	cityIDIndex.RLock()
	gazLoaded := cityIDIndex.loaded
	countryCovered := gazLoaded && len(cityIDIndex.byCity[country]) > 0
	cityIDIndex.RUnlock()

	if !gazLoaded {
		return false
	}

	inCountry := len(lookupGazetteerEntries(country, city)) > 0 || len(lookupCityEntries(country, city)) > 0
	if inCountry {
		if !hasCoords {
			return false
		}
		if inBox, known := InCountryBBox(country, lat, lon); known && !inBox {
			if g, ok := lookupGlobalTopCity(city); ok && g.Country != country {
				if haversineKm(lat, lon, g.Latitude, g.Longitude) <= 100.0 {
					return true
				}
			}
		}
		return false
	}

	if !countryCovered {
		return false
	}
	g, ok := lookupGlobalTopCity(city)
	if !ok || g.Country == "" || g.Country == country {
		return false
	}
	if g.Population >= 50000 {
		return true
	}
	if hasCoords && g.Population >= 10000 && haversineKm(lat, lon, g.Latitude, g.Longitude) <= 100.0 {
		return true
	}
	return false
}

func lookupGlobalTopCity(city string) (GlobalCityEntry, bool) {
	cleaned := output.CleanCity(city)
	norm := strnorm.NormalizeName(cleaned)
	if norm == "" {
		return GlobalCityEntry{}, false
	}
	cityIDIndex.RLock()
	defer cityIDIndex.RUnlock()
	if g, ok := cityIDIndex.globalTop[norm]; ok {
		return g, true
	}
	if strnorm.ContainsCyrillic(norm) {
		if lat, ok := strnorm.CyrToKnownLatin[norm]; ok {
			if g, ok := cityIDIndex.globalTop[lat]; ok {
				return g, true
			}
		}
		translit := strnorm.TransliterateRuToEn(norm)
		if g, ok := cityIDIndex.globalTop[translit]; ok {
			return g, true
		}
	}
	return GlobalCityEntry{}, false
}

func lookupGazetteerEntries(country, city string) []CityIDEntry {
	cityIDIndex.RLock()
	defer cityIDIndex.RUnlock()
	cm, ok := cityIDIndex.byCity[country]
	if !ok {
		return nil
	}
	cleaned := output.CleanCity(city)
	norm := strnorm.NormalizeName(cleaned)
	if norm == "" {
		return nil
	}
	if entries, ok := cm[norm]; ok && len(entries) > 0 {
		return entries
	}
	if strnorm.ContainsCyrillic(norm) {
		if lat, ok := strnorm.CyrToKnownLatin[norm]; ok {
			if entries, ok := cm[lat]; ok && len(entries) > 0 {
				return entries
			}
		}
		translit := strnorm.TransliterateRuToEn(norm)
		if entries, ok := cm[translit]; ok && len(entries) > 0 {
			return entries
		}
	} else if cyrs, ok := strnorm.LatinToKnownCyr[norm]; ok {
		for _, cyr := range cyrs {
			if entries, ok := cm[cyr]; ok && len(entries) > 0 {
				return entries
			}
		}
	}
	return nil
}

// lookupCityEntries normalises the city name and returns matching entries,
// trying transliteration as a fallback.
func lookupCityEntries(country, city string) []*GeoEntry {
	country = strings.ToUpper(strings.TrimSpace(country))
	zipIndex.RLock()
	defer zipIndex.RUnlock()
	cm, ok := zipIndex.byCity[country]
	if !ok {
		return nil
	}
	// Strip a parenthetical neighbourhood ("San Francisco (South Beach)" →
	// "San Francisco") before normalising. GeoNames indexes cities by their
	// canonical name; the suffix would never match.
	city = output.CleanCity(city)
	norm := strnorm.NormalizeName(city)
	if entries, ok := cm[norm]; ok && len(entries) > 0 {
		return entries
	}
	// If input was Cyrillic, try known Latin mapping and transliteration
	if strnorm.ContainsCyrillic(norm) {
		if lat, ok := strnorm.CyrToKnownLatin[norm]; ok {
			if entries, ok := cm[lat]; ok && len(entries) > 0 {
				return entries
			}
		}
		translit := strnorm.TransliterateRuToEn(norm)
		if entries, ok := cm[translit]; ok && len(entries) > 0 {
			return entries
		}
	} else if cyrs, ok := strnorm.LatinToKnownCyr[norm]; ok {
		// O(1) reverse lookup into known Cyrillic city names
		for _, cyr := range cyrs {
			if entries, ok := cm[cyr]; ok && len(entries) > 0 {
				return entries
			}
		}
	}
	return nil
}

// ----- Loader / indexer -----------------------------------------------------

func ensureDataDir() string {
	if err := os.MkdirAll(DataDir, 0755); err != nil {
		panic(fmt.Sprintf("Cannot create dir %s: %v", DataDir, err))
	}
	return DataDir
}

func fileSize(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "unknown"
	}
	size := float64(info.Size())
	units := []string{"B", "KB", "MB", "GB"}
	idx := 0
	for size >= 1024 && idx < len(units)-1 {
		size /= 1024
		idx++
	}
	return fmt.Sprintf("%.1f %s", size, units[idx])
}

func LoadGeoNamesZIP() error {
	ensureDataDir()
	zipPath := dataPath(GeoNamesZip)
	txtPath := dataPath(GeoNamesTxt)

	fmt.Printf("\n%s%s>> GeoNames index (postal + coords for snapping)%s\n", BD, CB, CR)

	if !fileExists(txtPath) {
		if !fileExists(zipPath) {
			fmt.Printf("%s>> Downloading %s%s\n", CY, GeoNamesURL, CR)
			if err := download(GeoNamesURL, zipPath); err != nil {
				return fmt.Errorf("download: %w", err)
			}
		}
		if err := unzipFile(zipPath, DataDir); err != nil {
			return fmt.Errorf("unzip: %w", err)
		}
	}

	return indexFile(txtPath, true)
}

func LoadGeoNamesGazetteer() error {
	ensureDataDir()
	zipPath := dataPath(GeoNamesCitiesZip)
	txtPath := dataPath(GeoNamesCitiesTxt)

	fmt.Printf("\n%s%s>> GeoNames gazetteer index (city geonameid)%s\n", BD, CB, CR)

	if !fileExists(txtPath) {
		if !fileExists(zipPath) {
			fmt.Printf("%s>> Downloading %s%s\n", CY, GeoNamesCitiesURL, CR)
			if err := download(GeoNamesCitiesURL, zipPath); err != nil {
				return fmt.Errorf("download: %w", err)
			}
		}
		if err := unzipFileTo(zipPath, DataDir, GeoNamesCitiesTxt); err != nil {
			return fmt.Errorf("unzip: %w", err)
		}
	}

	return indexGazetteerFile(txtPath, true)
}

type ProgressBar struct {
	Total, Current int64
	Width          int
	Prefix         string
	StartTime      time.Time
}

func NewProgressBar(total int64, prefix string) *ProgressBar {
	return &ProgressBar{Total: total, Width: 40, Prefix: prefix, StartTime: time.Now()}
}

func (pb *ProgressBar) Update(n int64) {
	pb.Current += n
	if pb.Total <= 0 {
		return
	}
	if pb.Current > pb.Total {
		pb.Current = pb.Total
	}
	percent := float64(pb.Current) / float64(pb.Total) * 100
	filled := int(percent / 100 * float64(pb.Width))
	if filled > pb.Width {
		filled = pb.Width
	}
	bar := strings.Repeat("=", filled) + strings.Repeat("-", pb.Width-filled)
	elapsed := time.Since(pb.StartTime).Seconds()
	speed := float64(pb.Current) / elapsed / 1024 / 1024
	fmt.Printf("\r%s%s%s [%s] %.1f%%  %.1f MB/s%s",
		CC, pb.Prefix, CR, bar, percent, speed, CGY)
}

func (pb *ProgressBar) Finish() { fmt.Printf("\n%s", CR) }

func download(url, destPath string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	out, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer out.Close()
	pb := NewProgressBar(resp.ContentLength, "   Download")
	buf := make([]byte, ChunkSize)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
			pb.Update(int64(n))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	pb.Finish()
	fmt.Printf("%s+ Saved:%s %s (%s)\n", CG, CR, destPath, fileSize(destPath))
	return nil
}

func unzipFile(zipPath, destDir string) error {
	return unzipFileTo(zipPath, destDir, GeoNamesTxt)
}

func unzipFileTo(zipPath, destDir, txtName string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	var target *zip.File
	for _, f := range r.File {
		if strings.HasSuffix(f.Name, ".txt") {
			target = f
			break
		}
	}
	if target == nil {
		return fmt.Errorf("no .txt in archive")
	}
	pb := NewProgressBar(int64(target.UncompressedSize64), "   Extract")
	rc, err := target.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(filepath.Join(destDir, txtName))
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, ChunkSize)
	for {
		n, err := rc.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
			pb.Update(int64(n))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	pb.Finish()
	os.Remove(zipPath)
	return nil
}

// indexFile parses the tab-separated GeoNames file and builds both indexes.
// Format (12 cols): country, postal, place, admin1, admin1code, admin2,
// admin2code, admin3, admin3code, latitude, longitude, accuracy.
func indexFile(path string, verbose bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, _ := file.Stat()
	var pb *ProgressBar
	if verbose {
		pb = NewProgressBar(info.Size(), "   Index")
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	count, cities, postals := 0, 0, 0
	bytesRead := int64(0)
	lastUpdate := time.Now()

	zipIndex.Lock()
	defer zipIndex.Unlock()
	zipIndex.byCity = make(map[string]map[string][]*GeoEntry)
	zipIndex.byPostal = make(map[string]map[string]*GeoEntry)

	for scanner.Scan() {
		line := scanner.Text()
		bytesRead += int64(len(line) + 1)
		parts := strings.Split(line, "\t")
		if len(parts) < 12 {
			continue
		}
		country := strings.ToUpper(parts[0])
		postal := strings.TrimSpace(parts[1])
		place := strings.TrimSpace(parts[2])
		admin1 := strings.TrimSpace(parts[3])
		admin1Code := strings.TrimSpace(parts[4])
		if postal == "" || place == "" {
			continue
		}
		lat, _ := strconv.ParseFloat(parts[9], 64)
		lon, _ := strconv.ParseFloat(parts[10], 64)

		entry := &GeoEntry{
			Postal:    postal,
			City:      place,
			CityNorm:  strnorm.NormalizeName(place),
			State:     admin1,
			StateCode: admin1Code,
			Latitude:  lat,
			Longitude: lon,
		}

		// Ensure country buckets exist
		if zipIndex.byCity[country] == nil {
			zipIndex.byCity[country] = make(map[string][]*GeoEntry)
			zipIndex.byPostal[country] = make(map[string]*GeoEntry)
		}

		// byCity
		if _, exists := zipIndex.byCity[country][entry.CityNorm]; !exists {
			cities++
		}
		zipIndex.byCity[country][entry.CityNorm] = append(zipIndex.byCity[country][entry.CityNorm], entry)

		// Parent-city alias.
		//
		// GeoNames Canada (and some KR/AU) data stores neighbourhood-level
		// place names like "Pointe-aux-Trembles (Montréal-Est)" rather than
		// the canonical city. Without aliasing, a search for "Montreal"
		// returns nothing for CA, even though every Montreal FSA is in the
		// index. The bracketed portion is added as an alias.
		//
		// Examples:
		//   "Pointe-aux-Trembles (Montréal-Est)" → alias "montreal est"
		//   "Saint-Louis (Montréal Central-Sud)" → alias "montreal central sud"
		// The first word of the bracketed name is also indexed because it is
		// often the parent city:
		//   "(Montréal-Est)" → first word "Montréal" → alias "montreal"
		//
		// Done only when the place name contains '(' to avoid over-eager
		// aliasing for cities that legitimately share a word.
		if openParen := strings.IndexByte(place, '('); openParen >= 0 {
			if closeParen := strings.IndexByte(place[openParen:], ')'); closeParen > 0 {
				inside := strings.TrimSpace(place[openParen+1 : openParen+closeParen])
				if inside != "" {
					// Full bracketed name (e.g. "montreal est")
					alias := strnorm.NormalizeName(inside)
					if alias != "" && alias != entry.CityNorm {
						zipIndex.byCity[country][alias] = append(zipIndex.byCity[country][alias], entry)
					}
					// First word of bracketed name (e.g. "montreal"). Use
					// the first space- or hyphen-separated token, since
					// "Montréal-Est" should reduce to "Montréal".
					firstWord := inside
					for _, sep := range []byte{' ', '-'} {
						if i := strings.IndexByte(firstWord, sep); i > 0 {
							firstWord = firstWord[:i]
							break
						}
					}
					firstAlias := strnorm.NormalizeName(firstWord)
					if firstAlias != "" && firstAlias != alias && firstAlias != entry.CityNorm {
						zipIndex.byCity[country][firstAlias] = append(zipIndex.byCity[country][firstAlias], entry)
					}
				}
			}
		}

		// byPostal — first one wins (multiple cities can share a ZIP, we
		// keep the first as the canonical reverse-lookup answer)
		if _, exists := zipIndex.byPostal[country][postal]; !exists {
			zipIndex.byPostal[country][postal] = entry
			postals++
		}
		clean := strnorm.NormalizePostal(country, postal)
		if clean != postal {
			if _, exists := zipIndex.byPostal[country][clean]; !exists {
				zipIndex.byPostal[country][clean] = entry
			}
		}

		count++
		if pb != nil && time.Since(lastUpdate) > 100*time.Millisecond {
			pb.Update(bytesRead - pb.Current)
			lastUpdate = time.Now()
		}
	}
	if pb != nil {
		pb.Update(bytesRead - pb.Current)
		pb.Finish()
	}
	zipIndex.loaded = true
	if verbose {
		fmt.Printf("%s+ Indexed:%s %d records, %d unique cities, %d postal codes\n",
			CG, CR, count, cities, postals)
	}
	return scanner.Err()
}

// indexGazetteerFile parses the main GeoNames table. cities1000.txt is used
// instead of allCountries.txt to keep the index small while covering the
// city-level records that IP geolocation normally emits.
//
// Main geoname table columns:
// 0 geonameid, 1 name, 2 asciiname, 3 alternatenames, 4 latitude,
// 5 longitude, 6 feature class, 7 feature code, 8 country code, ...
// 14 population.
func indexGazetteerFile(path string, verbose bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, _ := file.Stat()
	var pb *ProgressBar
	if verbose {
		pb = NewProgressBar(info.Size(), "   Index")
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	count, aliases := 0, 0
	bytesRead := int64(0)
	lastUpdate := time.Now()

	cityIDIndex.Lock()
	defer cityIDIndex.Unlock()
	cityIDIndex.byCity = make(map[string]map[string][]CityIDEntry)
	cityIDIndex.globalTop = make(map[string]GlobalCityEntry)
	cityIDIndex.bboxes = make(map[string]countryBBox)

	type countryCoords struct {
		minLat, maxLat float64
		lons           []float64
	}
	coordAccum := make(map[string]*countryCoords)

	for scanner.Scan() {
		line := scanner.Text()
		bytesRead += int64(len(line) + 1)
		parts := strings.Split(line, "\t")
		if len(parts) < 15 {
			continue
		}
		if parts[6] != "P" {
			continue
		}
		id64, err := strconv.ParseUint(parts[0], 10, 32)
		if err != nil || id64 == 0 {
			continue
		}
		country := strings.ToUpper(strings.TrimSpace(parts[8]))
		if country == "" {
			continue
		}
		lat, _ := strconv.ParseFloat(parts[4], 64)
		lon, _ := strconv.ParseFloat(parts[5], 64)
		pop, _ := strconv.ParseInt(parts[14], 10, 64)
		entry := CityIDEntry{
			GeonameID:  uint32(id64),
			Population: pop,
			Latitude:   lat,
			Longitude:  lon,
		}

		if lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180 && (lat != 0 || lon != 0) {
			acc := coordAccum[country]
			if acc == nil {
				acc = &countryCoords{minLat: lat, maxLat: lat}
				coordAccum[country] = acc
			} else {
				if lat < acc.minLat {
					acc.minLat = lat
				}
				if lat > acc.maxLat {
					acc.maxLat = lat
				}
			}
			acc.lons = append(acc.lons, lon)
		}

		canonicalNames := []string{parts[1], parts[2]}
		var altNames []string
		if parts[3] != "" {
			altNames = strings.Split(parts[3], ",")
		}

		if cityIDIndex.byCity[country] == nil {
			cityIDIndex.byCity[country] = make(map[string][]CityIDEntry)
		}
		seenForRow := make(map[string]struct{}, 4)

		addName := func(raw string, isCanonical bool) {
			norm := strnorm.NormalizeName(output.CleanCity(raw))
			if norm == "" {
				return
			}
			if _, dup := seenForRow[norm]; dup {
				return
			}
			seenForRow[norm] = struct{}{}

			list := cityIDIndex.byCity[country][norm]
			// Insert keeping list sorted by Population descending.
			inserted := false
			for i := range list {
				if list[i].GeonameID == entry.GeonameID {
					inserted = true
					break
				}
				if entry.Population > list[i].Population {
					list = append(list, CityIDEntry{})
					copy(list[i+1:], list[i:])
					list[i] = entry
					inserted = true
					break
				}
			}
			if !inserted {
				list = append(list, entry)
			}
			cityIDIndex.byCity[country][norm] = list
			aliases++

			// Global foreign-city index: include canonical names and non-short
			// alternate names (>= 4 runes) for cities with meaningful population
			// so short airport/region codes in alternatenames never cause false hits.
			if pop >= 10000 && (isCanonical || len([]rune(norm)) >= 4) && !isAllDigits(norm) {
				if old, ok := cityIDIndex.globalTop[norm]; !ok || pop > old.Population {
					cityIDIndex.globalTop[norm] = GlobalCityEntry{
						Country:    country,
						Population: pop,
						Latitude:   lat,
						Longitude:  lon,
					}
				}
			}
		}

		for _, name := range canonicalNames {
			addName(name, true)
		}
		for _, name := range altNames {
			addName(name, false)
		}

		count++
		if pb != nil && time.Since(lastUpdate) > 100*time.Millisecond {
			pb.Update(bytesRead - pb.Current)
			lastUpdate = time.Now()
		}
	}

	// Build padded per-country bounding boxes with minimal longitudinal arc
	// (handles antimeridian-crossing countries like RU, US, FJ, NZ, KI cleanly).
	const bboxPad = 2.0
	for cc, acc := range coordAccum {
		cityIDIndex.bboxes[cc] = computeCountryBBox(acc.minLat, acc.maxLat, acc.lons, bboxPad)
	}

	if pb != nil {
		pb.Update(bytesRead - pb.Current)
		pb.Finish()
	}
	cityIDIndex.loaded = true
	if verbose {
		fmt.Printf("%s+ Indexed:%s %d city records, %d city aliases, %d country bboxes\n",
			CG, CR, count, aliases, len(cityIDIndex.bboxes))
	}
	return scanner.Err()
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && r != ' ' {
			return false
		}
	}
	return true
}

func computeCountryBBox(minLat, maxLat float64, lons []float64, pad float64) countryBBox {
	bb := countryBBox{
		minLat: math.Max(-90, minLat-pad),
		maxLat: math.Min(90, maxLat+pad),
	}
	if len(lons) == 0 {
		bb.unrestricted = true
		return bb
	}
	sort.Float64s(lons)
	if len(lons) == 1 {
		bb.minLon = wrapLon(lons[0] - pad)
		bb.maxLon = wrapLon(lons[0] + pad)
		return bb
	}

	// Find the largest angular gap between consecutive sorted longitudes
	// (including the wrap-around gap across ±180°).
	maxGap := (lons[0] + 360.0) - lons[len(lons)-1]
	gapAfter := len(lons) - 1
	for i := 0; i < len(lons)-1; i++ {
		if gap := lons[i+1] - lons[i]; gap > maxGap {
			maxGap = gap
			gapAfter = i
		}
	}
	span := 360.0 - maxGap
	if span+2*pad >= 355.0 {
		bb.unrestricted = true
		return bb
	}
	startIdx := (gapAfter + 1) % len(lons)
	endIdx := gapAfter
	bb.minLon = wrapLon(lons[startIdx] - pad)
	bb.maxLon = wrapLon(lons[endIdx] + pad)
	return bb
}

func wrapLon(lon float64) float64 {
	for lon < -180 {
		lon += 360
	}
	for lon > 180 {
		lon -= 360
	}
	return lon
}

// ClearZipIndex frees the in-memory indexes once the build is complete.
func ClearZipIndex() {
	zipIndex.Lock()
	defer zipIndex.Unlock()
	zipIndex.byCity = nil
	zipIndex.byPostal = nil
	zipIndex.loaded = false
	runtime.GC()
}

func IsZipIndexLoaded() bool {
	zipIndex.RLock()
	defer zipIndex.RUnlock()
	return zipIndex.loaded
}

func IsGazetteerLoaded() bool {
	cityIDIndex.RLock()
	defer cityIDIndex.RUnlock()
	return cityIDIndex.loaded
}

// LoadGazetteerFile loads a GeoNames cities1000-format file directly from path.
// Useful for tools like qualitycheck and tests.
func LoadGazetteerFile(path string) error {
	return indexGazetteerFile(path, false)
}

// LoadZipFile loads a GeoNames postal-code file directly from path.
func LoadZipFile(path string) error {
	return indexFile(path, false)
}

var admin1Index struct {
	sync.RWMutex
	names  map[string]string // "CC.CODE" -> ASCII name
	loaded bool
}

// LoadAdmin1Codes loads GeoNames admin1CodesASCII.txt (format: "CC.CODE\tname\tasciiname\tgeonameid").
func LoadAdmin1Codes(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	m := make(map[string]string, 4096)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), "\t")
		if len(parts) < 3 {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(parts[0]))
		name := strings.TrimSpace(parts[2])
		if name == "" {
			name = strings.TrimSpace(parts[1])
		}
		if key != "" && name != "" {
			m[key] = name
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	admin1Index.Lock()
	admin1Index.names = m
	admin1Index.loaded = len(m) > 0
	admin1Index.Unlock()
	return nil
}

// LookupAdmin1Name resolves an ISO/GeoNames admin1 code (e.g. "DE-HE" or "US.CA")
// to its canonical ASCII subdivision name (e.g. "Hesse", "California").
func LookupAdmin1Name(country, code string) string {
	admin1Index.RLock()
	defer admin1Index.RUnlock()
	if !admin1Index.loaded {
		return ""
	}
	t := strings.ToUpper(strings.TrimSpace(code))
	if t == "" {
		return ""
	}
	// Convert ISO 3166-2 "DE-HE" -> "DE.HE"
	if len(t) >= 4 && t[2] == '-' {
		if name, ok := admin1Index.names[t[:2]+"."+t[3:]]; ok {
			return name
		}
	}
	cc := strings.ToUpper(strings.TrimSpace(country))
	if cc != "" {
		if name, ok := admin1Index.names[cc+"."+t]; ok {
			return name
		}
	}
	return ""
}
