package consensus

import (
	"testing"
)

type stubValidator struct {
	foreign map[string]bool // "CC|City"
}

func (s stubValidator) InCountryBBox(country string, lat, lon float64) (bool, bool) {
	return inStaticCountryBBox(country, lat, lon), true
}

func (s stubValidator) IsForeignCityMismatch(country, city string, lat, lon float64, hasCoords bool) bool {
	return s.foreign[country+"|"+city]
}

func TestCrossCountryNeverClustersOrDonatesCity(t *testing.T) {
	SetGeoValidator(nil)
	// Border / missing-city case: MaxMind says DE with empty city near border,
	// IP2Loc says NL with nearby city Venlo. Must NOT copy Venlo onto DE.
	cands := []Candidate{
		{
			Source:    "maxmind",
			Country:   "DE",
			Latitude:  51.35,
			Longitude: 6.20,
			HasCoords: true,
		},
		{
			Source:    "ip2loc",
			Country:   "NL",
			City:      "Venlo",
			State:     "Limburg",
			Postal:    "5911",
			Latitude:  51.37,
			Longitude: 6.17,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country == "DE" && got.City == "Venlo" {
		t.Fatalf("cross-country city leak: got Country=%q City=%q", got.Country, got.City)
	}
	if got.Country == "DE" && (got.Postal == "5911" || got.State == "Limburg") {
		t.Fatalf("cross-country postal/state leak: got %+v", got)
	}
}

func TestLowConfidenceFillBlocksCrossCountryAndConflictingCity(t *testing.T) {
	SetGeoValidator(nil)
	// Primary cluster is DE/Berlin with no postal; GB/London outlier must NOT
	// inject England or EC2N into DE.
	cands := []Candidate{
		{
			Source:    "maxmind",
			Country:   "DE",
			City:      "Berlin",
			Latitude:  52.52,
			Longitude: 13.405,
			HasCoords: true,
		},
		{
			Source:    "ip2loc",
			Country:   "DE",
			City:      "Berlin",
			Latitude:  52.52,
			Longitude: 13.405,
			HasCoords: true,
		},
		{
			Source:    "dbip",
			Country:   "GB",
			City:      "London",
			State:     "England",
			Postal:    "EC2N",
			Latitude:  51.5074,
			Longitude: -0.1278,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country != "DE" || got.City != "Berlin" {
		t.Fatalf("unexpected primary: %+v", got)
	}
	if got.Postal != "" || got.State != "" {
		t.Fatalf("outlier leaked state/postal into DE/Berlin: %+v", got)
	}

	// Same-country outlier claiming Munich must NOT inject Munich's postal/state
	// onto Berlin.
	candsSameCountry := []Candidate{
		cands[0],
		cands[1],
		{
			Source:    "dbip",
			Country:   "DE",
			City:      "Munich",
			State:     "Bavaria",
			Postal:    "80331",
			Latitude:  48.1351,
			Longitude: 11.5820,
			HasCoords: true,
		},
	}
	got2 := MergeCandidates(candsSameCountry, "DE")
	if got2.Postal != "" || got2.State != "" {
		t.Fatalf("Munich outlier leaked postal/state onto Berlin: %+v", got2)
	}
}

func TestSourceInternalDEWithLondonRejected(t *testing.T) {
	SetGeoValidator(stubValidator{
		foreign: map[string]bool{
			"DE|London": true,
		},
	})
	defer SetGeoValidator(nil)

	// DB-IP has broken row: DE + London + London coords.
	// MaxMind + IP2Loc correctly report GB + London.
	cands := []Candidate{
		{
			Source:    "dbip",
			Country:   "DE",
			City:      "London",
			State:     "England",
			Latitude:  51.5074,
			Longitude: -0.1278,
			HasCoords: true,
		},
		{
			Source:    "maxmind",
			Country:   "GB",
			City:      "London",
			State:     "England",
			Postal:    "EC2N",
			Latitude:  51.5074,
			Longitude: -0.1278,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country != "GB" || got.City != "London" {
		t.Fatalf("expected GB/London to beat broken DE/London, got %+v", got)
	}

	// Even when ONLY the broken DE/London row exists, London must be stripped.
	onlyBroken := MergeCandidates(cands[:1], "DE")
	if onlyBroken.City != "" || onlyBroken.HasCoords() {
		t.Fatalf("expected broken DE/London city & coords to be stripped, got %+v", onlyBroken)
	}
}

func TestTieBreakHonorsSourcePriorityOverDBIPIndexZero(t *testing.T) {
	SetGeoValidator(nil)
	// DB-IP is at index 0, MaxMind at index 1; both are valid singletons.
	// Priority for US/DE/GB is geofeed > maxmind > ip2loc > dbip.
	cands := []Candidate{
		{
			Source:    "dbip",
			Country:   "DE",
			City:      "Berlin",
			Latitude:  52.52,
			Longitude: 13.405,
			HasCoords: true,
		},
		{
			Source:    "maxmind",
			Country:   "GB",
			City:      "London",
			Latitude:  51.5074,
			Longitude: -0.1278,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country != "GB" || got.City != "London" {
		t.Fatalf("expected maxmind to beat dbip on singleton tie, got %+v", got)
	}
}

func TestCountryFallbackCoordsDoNotLeakIntoResult(t *testing.T) {
	SetGeoValidator(nil)
	// Primary has US country fallback centroid (37.7510, -97.8220) with city New York.
	// Fallback coords must be zeroed so secondary's real NY coords can fill in.
	cands := []Candidate{
		{
			Source:    "maxmind",
			Country:   "US",
			City:      "New York",
			Latitude:  37.7510,
			Longitude: -97.8220,
			HasCoords: true,
		},
		{
			Source:    "ip2loc",
			Country:   "US",
			City:      "New York",
			Latitude:  40.7128,
			Longitude: -74.0060,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "US")
	if got.Latitude < 40.0 || got.Latitude > 41.0 {
		t.Fatalf("expected real NY coords (~40.71), not leaked Kansas centroid; got (%v, %v)", got.Latitude, got.Longitude)
	}
}

func TestMoscowRealCoordsNotPenalizedAsFallback(t *testing.T) {
	SetGeoValidator(nil)
	c := Candidate{
		Source:    "sypex",
		Country:   "RU",
		City:      "Moscow",
		Latitude:  55.7558,
		Longitude: 37.6173,
		HasCoords: true,
	}
	trust := preValidateTrust(&c, "RU")
	if trust != 100 || !c.HasCoords {
		t.Fatalf("expected Moscow real coords to stay valid with trust=100, got trust=%d hasCoords=%v", trust, c.HasCoords)
	}

	// Without city, Moscow centroid IS treated as country fallback.
	cFallback := Candidate{
		Source:    "maxmind",
		Country:   "RU",
		Latitude:  55.7558,
		Longitude: 37.6173,
		HasCoords: true,
	}
	trustFallback := preValidateTrust(&cFallback, "RU")
	if trustFallback != 0 || cFallback.HasCoords || cFallback.Latitude != 0 {
		t.Fatalf("expected city-less RU fallback to be dropped, got trust=%d c=%+v", trustFallback, cFallback)
	}
}

func TestGeofeedWithISOStateClustersWithMaxMind(t *testing.T) {
	SetGeoValidator(nil)
	cands := []Candidate{
		{
			Source:  "geofeed",
			Country: "DE",
			State:   "DE-HE",
			City:    "Frankfurt",
			Postal:  "60311",
		},
		{
			Source:    "maxmind",
			Country:   "DE",
			State:     "Hesse",
			City:      "Frankfurt",
			Latitude:  50.1109,
			Longitude: 8.6821,
			HasCoords: true,
		},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country != "DE" || got.City != "Frankfurt" {
		t.Fatalf("unexpected merged record: %+v", got)
	}
	if !got.HasCoords() {
		t.Fatalf("expected geofeed+maxmind cluster to inherit maxmind coords, got %+v", got)
	}
	if got.State != "Hesse" {
		t.Fatalf("expected human-readable state Hesse to replace DE-HE, got %q", got.State)
	}
	if got.Confidence < 75 {
		t.Fatalf("expected high confidence from 2-source agreement, got %d", got.Confidence)
	}
}

func TestTwoStageCountryMajorityBeatsPublicGeofeedOutlier(t *testing.T) {
	SetGeoValidator(nil)
	// Three sources agree on country DE (with different German cities), while
	// one public opt-in geofeed claims US. Stage 1 country vote must pick DE.
	cands := []Candidate{
		{Source: "maxmind", Country: "DE", City: "Frankfurt", Latitude: 50.11, Longitude: 8.68, HasCoords: true},
		{Source: "ip2loc", Country: "DE", City: "Munich", Latitude: 48.13, Longitude: 11.58, HasCoords: true},
		{Source: "dbip", Country: "DE", City: "Berlin", Latitude: 52.52, Longitude: 13.40, HasCoords: true},
		{Source: "geofeed-public", Country: "US", City: "Ashburn"},
	}

	got := MergeCandidates(cands, "DE")
	if got.Country != "DE" {
		t.Fatalf("expected Stage 1 country majority DE, got %+v", got)
	}
	if got.City == "Ashburn" {
		t.Fatalf("US city Ashburn leaked into DE record: %+v", got)
	}
}

func TestCountrylessSypexNeverLeaksMoscowIntoUSOrNL(t *testing.T) {
	SetGeoValidator(nil)
	// MaxMind + IP2Loc say US (no city), Sypex returns Moscow with empty Country.
	// Must NOT produce Country="US", City="Moscow".
	cands := []Candidate{
		{Source: "dbip", Country: "RU", City: "Moscow", Latitude: 55.7558, Longitude: 37.6173, HasCoords: true},
		{Source: "sypex", Country: "", City: "Moscow", Latitude: 55.7558, Longitude: 37.6173, HasCoords: true},
		{Source: "maxmind", Country: "US", Latitude: 37.751, Longitude: -97.822, HasCoords: true},
		{Source: "ip2loc", Country: "US", Latitude: 37.751, Longitude: -97.822, HasCoords: true},
	}

	got := MergeCandidates(cands, "RU")
	if got.Country == "US" && got.City == "Moscow" {
		t.Fatalf("country-less sypex leaked Moscow into US: %+v", got)
	}
}
