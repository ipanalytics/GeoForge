package strnorm

import "testing"

func TestNormalizeNameDiacritics(t *testing.T) {
	cases := map[string]string{
		"München":          "munchen",
		"Łódź":             "lodz",
		"Kraków":           "krakow",
		"Saint-Petersburg": "st petersburg",
		"St. Petersburg":   "st petersburg",
		"Brașov":           "brasov",
		"Tromsø":           "tromso",
		"Malmö":            "malmo",
		"Gdańsk":           "gdansk",
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLatinToKnownCyr(t *testing.T) {
	cyrs := LatinToKnownCyr["moscow"]
	if len(cyrs) == 0 || cyrs[0] != "москва" {
		t.Errorf("LatinToKnownCyr[moscow] = %v, want [москва]", cyrs)
	}
}

func TestIsISO3166Subdivision(t *testing.T) {
	yes := []string{"DE-HE", "US-CA", "RU-MOW", "GB-ENG", "FR-75", "JP-13"}
	for _, s := range yes {
		if !IsISO3166Subdivision(s) {
			t.Errorf("expected IsISO3166Subdivision(%q) = true", s)
		}
	}
	no := []string{"Hesse", "California", "DE", "New York", "US-California", "de-he"}
	for _, s := range no {
		if IsISO3166Subdivision(s) {
			t.Errorf("expected IsISO3166Subdivision(%q) = false", s)
		}
	}
}
