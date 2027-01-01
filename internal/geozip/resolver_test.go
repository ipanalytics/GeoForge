package geozip

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func TestGazetteerValidationAndLookups(t *testing.T) {
	// GeoNames cities1000 tab-separated format (15+ columns):
	// 0:id 1:name 2:ascii 3:alts 4:lat 5:lon 6:class 7:code 8:cc 9..13 14:pop
	citiesData := "" +
		"2643743\tLondon\tLondon\tLondres,Лондон\t51.50853\t-0.12574\tP\tPPLC\tGB\t\t\t\t\t\t8961989\n" +
		"2950159\tBerlin\tBerlin\tБерлин\t52.52437\t13.41053\tP\tPPLC\tDE\t\t\t\t\t\t3426354\n" +
		"2925533\tFrankfurt am Main\tFrankfurt am Main\tFrankfurt\t50.11552\t8.68417\tP\tPPLA3\tDE\t\t\t\t\t\t650000\n" +
		"2867714\tMünchen\tMunchen\tMunich\t48.13743\t11.57549\tP\tPPLA\tDE\t\t\t\t\t\t1260391\n" +
		"4298960\tLondon\tLondon\t\t37.12898\t-84.08326\tP\tPPLA2\tUS\t\t\t\t\t\t8000\n" +
		"4250542\tSpringfield\tSpringfield\t\t39.80172\t-89.64371\tP\tPPLA\tUS\t\t\t\t\t\t116565\n" +
		"4951788\tSpringfield\tSpringfield\t\t42.10148\t-72.58981\tP\tPPLA2\tUS\t\t\t\t\t\t154341\n" +
		"2122090\tAnadyr\tAnadyr\t\t64.73424\t177.5103\tP\tPPLA\tRU\t\t\t\t\t\t13045\n" +
		"2123628\tUelen\tUelen\t\t66.1608\t-169.808\tP\tPPL\tRU\t\t\t\t\t\t720\n" +
		"524901\tMoscow\tMoscow\tMoskva,Москва\t55.75222\t37.61556\tP\tPPLC\tRU\t\t\t\t\t\t10381222\n"

	zipData := "" +
		"US\t01101\tSpringfield\tMassachusetts\tMA\t\t\t\t\t42.1015\t-72.5898\t4\n" +
		"US\t62701\tSpringfield\tIllinois\tIL\t\t\t\t\t39.8017\t-89.6437\t4\n" +
		"DE\t10115\tBerlin\tBerlin\tBE\t\t\t\t\t52.5323\t13.3846\t4\n" +
		"DE\t80331\tMünchen\tBayern\tBY\t\t\t\t\t48.1374\t11.5755\t4\n" +
		"GB\tEC2N\tLondon\tEngland\tENG\t\t\t\t\t51.5145\t-0.0835\t4\n"

	if err := LoadGazetteerFile(writeTempFile(t, "cities1000.txt", citiesData)); err != nil {
		t.Fatalf("LoadGazetteerFile: %v", err)
	}
	if err := LoadZipFile(writeTempFile(t, "allCountries.txt", zipData)); err != nil {
		t.Fatalf("LoadZipFile: %v", err)
	}

	// 1. Country/city mismatch detection
	if !IsForeignCityMismatch("DE", "London", 0, 0, false) {
		t.Errorf("expected DE + London to be flagged as foreign city mismatch")
	}
	if !IsForeignCityMismatch("de", "London", 51.5, -0.12, true) {
		t.Errorf("expected lowercase de + London to be flagged")
	}
	if IsForeignCityMismatch("GB", "London", 51.5, -0.12, true) {
		t.Errorf("did not expect GB + London to be flagged")
	}
	if IsForeignCityMismatch("DE", "Munich", 48.13, 11.57, true) {
		t.Errorf("did not expect DE + Munich (altname of München) to be flagged")
	}
	if IsForeignCityMismatch("DE", "Kleinkleckersdorf", 50.0, 10.0, true) {
		t.Errorf("did not expect unknown small local village to be flagged")
	}
	// Homonym with wrong-country coords: US + London + London UK coords
	if !IsForeignCityMismatch("US", "London", 51.5085, -0.1257, true) {
		t.Errorf("expected US + London + UK coords to be flagged")
	}
	// Homonym with right-country coords: US + London + Kentucky coords
	if IsForeignCityMismatch("US", "London", 37.13, -84.08, true) {
		t.Errorf("did not expect US + London + KY coords to be flagged")
	}

	// 2. Nearest-entry snapping picks Springfield IL instead of failing on entries[0] (MA)
	lat, lon, ok := SnapCoordsToGeoNames("US", "Springfield", "", 39.79, -89.65)
	if !ok || lat < 39.0 || lat > 40.5 {
		t.Fatalf("expected snap to Springfield IL (~39.80, -89.64), got (%v, %v, %v)", lat, lon, ok)
	}

	// 3. Coordinate-aware geoname ID picks Springfield IL over higher-pop Springfield MA
	if id := FindCityGeonameIDNear("US", "Springfield", 39.79, -89.65); id != 4250542 {
		t.Errorf("FindCityGeonameIDNear(US, Springfield IL) = %d, want 4250542", id)
	}
	if id := FindCityGeonameIDNear("US", "Springfield", 42.10, -72.59); id != 4951788 {
		t.Errorf("FindCityGeonameIDNear(US, Springfield MA) = %d, want 4951788", id)
	}

	// 4. FindZipByCityNear uses coords when state spelling differs ("Bavaria" vs "Bayern")
	if z := FindZipByCityNear("US", "", "Springfield", 39.79, -89.65); z != "62701" {
		t.Errorf("FindZipByCityNear(Springfield IL) = %q, want 62701", z)
	}

	// 5. FindCityByPostalNear rejects postal code far from existing coordinates
	if e := FindCityByPostalNear("US", "01101", 39.79, -89.65); e != nil {
		t.Errorf("expected distant postal 01101 (MA) to be rejected for IL coords, got %+v", e)
	}
	if e := FindCityByPostalNear("US", "62701", 39.79, -89.65); e == nil || e.City != "Springfield" {
		t.Errorf("expected nearby postal 62701 to match Springfield, got %+v", e)
	}

	// 6. Antimeridian bbox for RU includes Moscow (37.6), Anadyr (177.5), Uelen (-169.8), excludes London (-0.12)
	if inBox, known := InCountryBBox("RU", 66.16, -169.8); !known || !inBox {
		t.Errorf("expected Uelen (-169.8) inside RU bbox")
	}
	if inBox, known := InCountryBBox("RU", 51.5, -0.12); !known || inBox {
		t.Errorf("expected London (-0.12) outside RU bbox")
	}
}
