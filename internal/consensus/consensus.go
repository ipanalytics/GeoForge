package consensus

import (
	"math"
	"sort"
	"strings"

	"geoip-builder/internal/refdata"
	"geoip-builder/internal/strnorm"
)

// Candidate is one source's view of a single IP record. Treating each source
// as an immutable snapshot keeps source semantics independent until merge time.
type Candidate struct {
	Source    string // "dbip" | "maxmind" | "ip2loc" | "sypex"
	Country   string // ISO 3166-1 alpha-2 from the source
	State     string
	City      string
	CityRu    string // Cyrillic name where available (Sypex)
	Postal    string
	Latitude  float64
	Longitude float64
	HasCoords bool
	Trust     int // set by preValidateTrust, 0..100
}

// MergedRecord is the consensus output written to MMDB.
type MergedRecord struct {
	Country         string
	RegistryCountry string
	State           string
	City            string
	CityRu          string
	Postal          string
	Latitude        float64
	Longitude       float64
	GeonameID       int64    // when coords were snapped to GeoNames, transparency
	Confidence      int      // 0..100, how sure are we
	Sources         []string // contributing sources
	Snapped         bool     // true if coords come from GeoNames, not a donor
}

func (r MergedRecord) HasCoords() bool {
	return r.Latitude != 0 || r.Longitude != 0
}

// AgreementLevel classifies how much two candidates agree.
type AgreementLevel int

const (
	AgreementConflict AgreementLevel = iota
	AgreementWeak
	AgreementModerate
	AgreementGood
	AgreementHigh
)

// MatchScore is the result of comparing two candidates.
type MatchScore struct {
	GeoProximity int // -1 if N/A (missing coords), else 0..100
	NameMatch    int // 0..100
	PostalMatch  int // -1 if N/A, else 0..100
	StateMatch   int // -1 if N/A, else 0..100
	Total        int // weighted average, 0..100
	Agreement    AgreementLevel
}

// ScoreWeights — sum need not equal 1; weighted average normalises by
// the sum of *applicable* weights (so missing PostalMatch doesn't drag the
// total down). Tweak these to push the system toward different priorities.
var ScoreWeights = struct {
	Geo, Name, Postal, State float64
}{
	Geo:    0.35,
	Name:   0.30,
	Postal: 0.20,
	State:  0.15,
}

// Distance buckets for the geo-proximity score. Tuned for the realities of
// IP geolocation (where most "errors" are wrong-city-in-the-right-region).
const (
	distSameSpot    = 5.0   // 100
	distSameUrban   = 25.0  // 85
	distSameMetro   = 75.0  // 65
	distSameRegion  = 200.0 // 40
	distSameCountry = 500.0 // 15
	// > 500 km → 0
)

// MergeCandidates is the main entry point of the consensus engine.
//
// Pipeline:
//  1. Pre-validate each candidate (drop Null Island, country fallbacks, ...)
//  2. Compute all pairwise agreements
//  3. Find the largest mutually-agreeing cluster — this is the "truth set"
//  4. Inside the cluster, pick the primary by per-country priority
//  5. Donate empty fields from secondaries, with field-level safety rules
//  6. Compute final confidence
//
// Coordinate normalization happens later in main.go via the GeoNames index.
func MergeCandidates(candidates []Candidate, country string) MergedRecord {
	fallbackCountry := strings.ToUpper(strings.TrimSpace(country))
	if len(candidates) == 0 {
		return MergedRecord{Country: fallbackCountry}
	}

	// 1. Pre-validate on a local copy so caller's slice is never mutated.
	// Also collect country-level votes (including country-only geofeeds and
	// ipinfo) for Stage 1 country consensus.
	valid := make([]Candidate, 0, len(candidates))
	countryVotes := make(map[string]int)
	countryBestRank := make(map[string]int)
	for _, c := range candidates {
		normCC := normalizeCountryCode(c.Country)
		if normCC != "" {
			w := countryVoteWeight(c.Source, normCC)
			if w > 0 {
				countryVotes[normCC] += w
				r := refdata.PriorityRank(c.Source, normCC)
				if old, ok := countryBestRank[normCC]; !ok || r < old {
					countryBestRank[normCC] = r
				}
			}
		}
		c.Trust = preValidateTrust(&c, fallbackCountry)
		if c.Trust > 0 {
			valid = append(valid, c)
		}
	}

	// Stage 1: Country Consensus (weighted majority vote across all sources).
	// Prevents a single outlier from overriding 2+ sources that agree on the
	// country even if they disagree on which city inside that country.
	winningCountry := pickWinningCountry(countryVotes, countryBestRank, fallbackCountry)

	if len(valid) == 0 {
		return MergedRecord{Country: winningCountry}
	}

	// Stage 2: Filter valid city/geo candidates STRICTLY to winningCountry.
	// Candidates with empty Country must NEVER slip into another country's
	// stage-2 pool (prevents country-less Sypex "Moscow"/"Aqtöbe" from
	// attaching to US/NL/CZ).
	stage2 := make([]Candidate, 0, len(valid))
	for _, c := range valid {
		if winningCountry == "" || (c.Country != "" && strings.EqualFold(c.Country, winningCountry)) {
			stage2 = append(stage2, c)
		}
	}
	if len(stage2) == 0 {
		// Country won by country-only signals (e.g. verified country-only geofeed
		// + ipinfo), and no city-level candidate exists for that country.
		return MergedRecord{
			Country:    winningCountry,
			Confidence: 40,
		}
	}

	// 2. Find consensus cluster (largest mutually-agreeing subset in winningCountry).
	cluster := findConsensusCluster(stage2, winningCountry)

	// 3. Determine cluster's country.
	clusterCountry := clusterCountryCode(cluster, winningCountry)

	// 4. Pick primary inside the cluster by per-country priority.
	ordered := orderByPriority(cluster, clusterCountry)
	primary := ordered[0]

	// 5. Build the merged record starting from primary.
	// Copy coordinates ONLY when primary.HasCoords is true so rejected
	// centroids / out-of-bbox coordinates never leak into the output.
	result := MergedRecord{
		Country: primary.Country,
		State:   primary.State,
		City:    primary.City,
		CityRu:  primary.CityRu,
		Postal:  primary.Postal,
		Sources: []string{primary.Source},
	}
	if primary.HasCoords {
		result.Latitude = primary.Latitude
		result.Longitude = primary.Longitude
	}
	if result.Country == "" {
		result.Country = clusterCountry
	}

	// Enrich missing fields from remaining cluster members in priority order.
	for _, c := range ordered[1:] {
		s := computeMatchScore(primary, c)
		result = enrichWith(result, c, s)
	}

	// 6. Allow same-country, non-contradicting candidates OUTSIDE the cluster
	// to fill empty administrative fields only.
	for _, c := range stage2 {
		if inSlice(cluster, c) {
			continue
		}
		result = lowConfidenceFill(result, c)
	}

	// 7. Confidence
	result.Confidence = computeConfidence(result, cluster, len(stage2))

	return result
}

func countryVoteWeight(source, country string) int {
	switch source {
	case "geofeed-verified", "geofeed":
		return 3
	case "sypex":
		if refdata.CISCountries[country] {
			return 2
		}
		return 1
	case "maxmind", "ip2loc", "ipinfo":
		return 2
	case "geofeed-public", "dbip", "asn-hint":
		return 1
	default:
		return 1
	}
}

func pickWinningCountry(votes map[string]int, bestRank map[string]int, fallback string) string {
	bestCC := ""
	bestVotes := 0
	bestPri := 10000
	for cc, v := range votes {
		pri := bestRank[cc]
		if v > bestVotes || (v == bestVotes && pri < bestPri) || (v == bestVotes && pri == bestPri && cc < bestCC) {
			bestCC = cc
			bestVotes = v
			bestPri = pri
		}
	}
	if bestCC != "" {
		return bestCC
	}
	return fallback
}

// ApplySnapBonus applies the +5 GeoNames coordinate-snapping confidence bonus
// (capped at 100) after post-consensus snapping succeeds.
func ApplySnapBonus(r *MergedRecord) {
	if r == nil || !r.Snapped {
		return
	}
	r.Confidence += 5
	if r.Confidence > 100 {
		r.Confidence = 100
	}
}

func clusterCountryCode(cluster []Candidate, fallback string) string {
	for _, c := range cluster {
		if c.Country != "" {
			return c.Country
		}
	}
	return fallback
}

// findConsensusCluster builds a graph where edge (i,j) exists iff candidates
// i and j have AgreementGood or higher (which already enforces country match).
// It returns the largest mutually-agreeing clique, breaking ties by:
//  1. higher total trust
//  2. better best-source priority rank (e.g. geofeed > maxmind > ip2loc > dbip)
//  3. higher field completeness (city + coords > partial)
func findConsensusCluster(cands []Candidate, fallbackCountry string) []Candidate {
	n := len(cands)
	if n <= 1 {
		return cands
	}

	adj := make([][]bool, n)
	for i := range adj {
		adj[i] = make([]bool, n)
	}
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			s := computeMatchScore(cands[i], cands[j])
			if s.Agreement >= AgreementGood {
				adj[i][j] = true
				adj[j][i] = true
			}
		}
	}

	var bestClique []int
	if n <= 16 {
		// Exact maximum clique search — instantaneous for typical n <= 5 and
		// prevents transitive chaining across disagreeing candidates.
		cur := make([]int, 0, n)
		var dfs func(start int)
		dfs = func(start int) {
			if len(cur) > 0 && isBetterCluster(cands, cur, bestClique, fallbackCountry) {
				bestClique = append(bestClique[:0], cur...)
			}
			for v := start; v < n; v++ {
				if len(cur)+(n-v) < len(bestClique) {
					break
				}
				ok := true
				for _, u := range cur {
					if !adj[u][v] {
						ok = false
						break
					}
				}
				if !ok {
					continue
				}
				cur = append(cur, v)
				dfs(v + 1)
				cur = cur[:len(cur)-1]
			}
		}
		dfs(0)
	} else {
		// Fallback for unusually large candidate sets: BFS components.
		visited := make([]bool, n)
		for i := 0; i < n; i++ {
			if visited[i] {
				continue
			}
			component := []int{}
			queue := []int{i}
			visited[i] = true
			for len(queue) > 0 {
				v := queue[0]
				queue = queue[1:]
				component = append(component, v)
				for w := 0; w < n; w++ {
					if adj[v][w] && !visited[w] {
						visited[w] = true
						queue = append(queue, w)
					}
				}
			}
			if isBetterCluster(cands, component, bestClique, fallbackCountry) {
				bestClique = component
			}
		}
	}

	out := make([]Candidate, 0, len(bestClique))
	for _, idx := range bestClique {
		out = append(out, cands[idx])
	}
	return out
}

func isBetterCluster(cands []Candidate, a, b []int, fallbackCountry string) bool {
	if len(b) == 0 {
		return len(a) > 0
	}
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	ta := clusterTrust(cands, a)
	tb := clusterTrust(cands, b)
	if ta != tb {
		return ta > tb
	}
	ra := bestClusterRank(cands, a, fallbackCountry)
	rb := bestClusterRank(cands, b, fallbackCountry)
	if ra != rb {
		return ra < rb
	}
	return clusterRichness(cands, a) > clusterRichness(cands, b)
}

func clusterTrust(cands []Candidate, indices []int) int {
	t := 0
	for _, i := range indices {
		t += cands[i].Trust
	}
	return t
}

func bestClusterRank(cands []Candidate, indices []int, fallbackCountry string) int {
	cc := fallbackCountry
	for _, i := range indices {
		if cands[i].Country != "" {
			cc = cands[i].Country
			break
		}
	}
	best := 1000
	for _, i := range indices {
		if r := refdata.PriorityRank(cands[i].Source, cc); r < best {
			best = r
		}
	}
	return best
}

func clusterRichness(cands []Candidate, indices []int) int {
	r := 0
	for _, i := range indices {
		c := cands[i]
		if c.City != "" || c.CityRu != "" {
			r += 2
		}
		if c.HasCoords {
			r++
		}
		if c.Postal != "" {
			r++
		}
	}
	return r
}

// orderByPriority returns a copy of cluster sorted by per-country source
// priority rank, breaking ties by trust score.
func orderByPriority(cluster []Candidate, country string) []Candidate {
	sorted := make([]Candidate, len(cluster))
	copy(sorted, cluster)
	if len(sorted) <= 1 {
		return sorted
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		ri := refdata.PriorityRank(sorted[i].Source, country)
		rj := refdata.PriorityRank(sorted[j].Source, country)
		if ri != rj {
			return ri < rj
		}
		return sorted[i].Trust > sorted[j].Trust
	})
	return sorted
}

// computeMatchScore is the heart of the multi-factor system. Two candidates
// are compared on every available dimension; missing dimensions are skipped
// rather than treated as zero; incomplete dimensions are not penalized.
// Candidates claiming different countries never agree.
func computeMatchScore(a, b Candidate) MatchScore {
	s := MatchScore{GeoProximity: -1, PostalMatch: -1, StateMatch: -1}

	// Hard country isolation: two candidates from different countries must
	// never form a consensus cluster or cross-pollinate city/postal/coords.
	if a.Country != "" && b.Country != "" && !strings.EqualFold(a.Country, b.Country) {
		s.Agreement = AgreementConflict
		return s
	}

	// --- Geo proximity (graded, skipped when either side lacks coords) ---
	if a.HasCoords && b.HasCoords {
		d := haversineKm(a.Latitude, a.Longitude, b.Latitude, b.Longitude)
		switch {
		case d < distSameSpot:
			s.GeoProximity = 100
		case d < distSameUrban:
			s.GeoProximity = 85
		case d < distSameMetro:
			s.GeoProximity = 65
		case d < distSameRegion:
			s.GeoProximity = 40
		case d < distSameCountry:
			s.GeoProximity = 15
		default:
			s.GeoProximity = 0
		}
	}

	// --- Name match ---
	s.NameMatch = compareCityNames(a.City, b.City, a.CityRu, b.CityRu)

	// --- Postal ---
	if a.Postal != "" && b.Postal != "" {
		na := strnorm.NormalizePostal(a.Country, a.Postal)
		nb := strnorm.NormalizePostal(b.Country, b.Postal)
		switch {
		case na == nb:
			s.PostalMatch = 100
		case len(na) >= 3 && len(nb) >= 3 && na[:3] == nb[:3]:
			// Same prefix → same region (e.g. Russian indices share first 3 digits)
			s.PostalMatch = 60
		default:
			s.PostalMatch = 0
		}
	}

	// --- State ---
	if a.State != "" && b.State != "" {
		s.StateMatch = compareStates(a.State, b.State)
	}

	// --- Weighted average over applicable dimensions ---
	var sum, weight float64
	if s.GeoProximity >= 0 {
		sum += float64(s.GeoProximity) * ScoreWeights.Geo
		weight += ScoreWeights.Geo
	}
	if s.NameMatch >= 0 && (a.City != "" || a.CityRu != "") && (b.City != "" || b.CityRu != "") {
		sum += float64(s.NameMatch) * ScoreWeights.Name
		weight += ScoreWeights.Name
	}
	if s.PostalMatch >= 0 {
		sum += float64(s.PostalMatch) * ScoreWeights.Postal
		weight += ScoreWeights.Postal
	}
	if s.StateMatch >= 0 {
		sum += float64(s.StateMatch) * ScoreWeights.State
		weight += ScoreWeights.State
	}
	if weight == 0 {
		s.Agreement = AgreementConflict
		return s
	}
	s.Total = int(math.Round(sum / weight))

	switch {
	case s.Total >= 80:
		s.Agreement = AgreementHigh
	case s.Total >= 60:
		s.Agreement = AgreementGood
	case s.Total >= 40:
		s.Agreement = AgreementModerate
	case s.Total >= 20:
		s.Agreement = AgreementWeak
	default:
		s.Agreement = AgreementConflict
	}
	return s
}

// enrichWith merges secondary candidate `c` into `result` according to the
// agreement level. Stricter agreement permits more fields to be contributed.
func enrichWith(result MergedRecord, c Candidate, s MatchScore) MergedRecord {
	if result.Country != "" && (c.Country == "" || !strings.EqualFold(result.Country, c.Country)) {
		return result
	}

	contributed := false

	switch s.Agreement {
	case AgreementHigh, AgreementGood:
		// Free donation of any empty field
		if result.City == "" && c.City != "" {
			result.City = c.City
			contributed = true
		}
		if result.CityRu == "" && c.CityRu != "" {
			result.CityRu = c.CityRu
			contributed = true
		}
		if (result.State == "" || strnorm.IsISO3166Subdivision(result.State)) &&
			c.State != "" && !strnorm.IsISO3166Subdivision(c.State) {
			result.State = c.State
			contributed = true
		} else if result.State == "" && c.State != "" {
			result.State = c.State
			contributed = true
		}
		if result.Postal == "" && c.Postal != "" {
			result.Postal = c.Postal
			contributed = true
		}
		if !result.HasCoords() && c.HasCoords {
			result.Latitude = c.Latitude
			result.Longitude = c.Longitude
			contributed = true
		}

	case AgreementModerate:
		// Only safe administrative fields, postal needs state confirmation
		if result.State == "" && c.State != "" {
			result.State = c.State
			contributed = true
		}
		if result.Postal == "" && c.Postal != "" && s.StateMatch > 50 {
			result.Postal = c.Postal
			contributed = true
		}

	case AgreementWeak, AgreementConflict:
		// Don't trust this source's data, even for empty fields
	}

	if contributed {
		result.Sources = append(result.Sources, c.Source)
	}
	return result
}

// lowConfidenceFill is for sources OUTSIDE the consensus cluster — they may
// fill empty administrative fields ONLY when they agree on the country and do
// not contradict the merged city, state, or coordinates.
func lowConfidenceFill(result MergedRecord, c Candidate) MergedRecord {
	if c.Trust < 50 {
		return result
	}
	if result.Country != "" && (c.Country == "" || !strings.EqualFold(result.Country, c.Country)) {
		return result
	}
	// Never mix fields from a candidate that explicitly claims a different city.
	if result.City != "" && (c.City != "" || c.CityRu != "") {
		if compareCityNames(result.City, c.City, "", c.CityRu) < 75 {
			return result
		}
	}
	dist := -1.0
	if result.HasCoords() && c.HasCoords {
		dist = haversineKm(result.Latitude, result.Longitude, c.Latitude, c.Longitude)
	}

	contributed := false
	// Postal: only if missing, not contradicted by coords, and either result
	// has no city yet or candidate explicitly corroborates the city.
	if result.Postal == "" && c.Postal != "" && (dist < 0 || dist <= 75.0) {
		if result.City == "" || c.City != "" || c.CityRu != "" {
			result.Postal = c.Postal
			contributed = true
		}
	}
	// State: only if missing and not contradicted by distant coordinates.
	if result.State == "" && c.State != "" && (dist < 0 || dist <= 150.0) {
		result.State = c.State
		contributed = true
	}
	if contributed {
		result.Sources = append(result.Sources, c.Source+"?") // marked with ?
	}
	return result
}

// computeConfidence translates the merge process into a 0..100 score that
// downstream consumers can use to filter records.
func computeConfidence(r MergedRecord, cluster []Candidate, totalValid int) int {
	score := 0

	// Core agreement: how many sources backed this result?
	switch len(cluster) {
	case 0, 1:
		score += 25
	case 2:
		score += 50
	default:
		score += 65
	}

	// All sources agreed (no outliers)?
	if len(cluster) == totalValid && totalValid >= 2 {
		score += 5
	}

	// Field completeness
	if r.City != "" {
		score += 10
	}
	if r.State != "" {
		score += 5
	}
	if r.Postal != "" {
		score += 10
	}
	if r.HasCoords() {
		score += 5
	}

	// Coordinate snapping bonus — implies at least one external source agreed
	// with the city name (snapping requires a GeoNames hit).
	if r.Snapped {
		score += 5
	}

	if score > 100 {
		score = 100
	}
	return score
}

// haversineKm — great-circle distance in km. Fast Go implementation.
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
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(rem))
	return R * c
}

func inSlice(s []Candidate, c Candidate) bool {
	for _, x := range s {
		if x.Source == c.Source {
			return true
		}
	}
	return false
}
