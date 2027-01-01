package enrich

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestEnrichEngineAndBogonDetection(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "clouds"), 0755)
	os.MkdirAll(filepath.Join(dir, "lists"), 0755)
	os.MkdirAll(filepath.Join(dir, "geofeeds"), 0755)

	os.WriteFile(filepath.Join(dir, "dbip-asn-lite.csv"),
		[]byte("52.58.0.0,52.58.255.255,16509,Amazon.com Inc.\n198.51.100.0,198.51.100.255,64512,Example ISP\n"), 0644)
	os.WriteFile(filepath.Join(dir, "peeringdb-net.json"),
		[]byte(`{"data":[{"asn":16509,"info_type":"Content"},{"asn":64512,"info_type":"Cable/DSL/ISP"}]}`), 0644)
	os.WriteFile(filepath.Join(dir, "clouds", "aws-ip-ranges.json"),
		[]byte(`{"prefixes":[{"ip_prefix":"52.58.0.0/16","region":"eu-central-1"}]}`), 0644)
	os.WriteFile(filepath.Join(dir, "lists", "tor-exit.txt"),
		[]byte("185.220.101.1\n"), 0644)
	os.WriteFile(filepath.Join(dir, "lists", "vpn.txt"),
		[]byte("45.83.220.0/24\n"), 0644)
	os.WriteFile(filepath.Join(dir, "geofeeds", "icloud-private-relay.csv"),
		[]byte("172.224.224.0/24,DE,DE-HE,Frankfurt,\n"), 0644)
	os.WriteFile(filepath.Join(dir, "lists", "spamhaus-drop-v4.json"),
		[]byte("{\"cidr\":\"91.200.12.0/22\",\"sblid\":\"SBL123\"}\n"), 0644)

	eng := Load(dir)
	defer eng.Close()

	// AWS Frankfurt IP
	awsInfo := eng.Lookup(netip.MustParseAddr("52.58.1.10"))
	if awsInfo.ASN != 16509 || awsInfo.CloudProvider != "aws" || awsInfo.CloudRegion != "eu-central-1" || !awsInfo.IsDatacenter {
		t.Fatalf("unexpected AWS info: %+v", awsInfo)
	}
	if geo, ok := CloudRegionGeo(awsInfo.CloudProvider, awsInfo.CloudRegion); !ok || geo.Country != "DE" || geo.City != "Frankfurt" {
		t.Fatalf("unexpected AWS CloudRegionGeo: %+v ok=%v", geo, ok)
	}

	// Tor exit
	torInfo := eng.Lookup(netip.MustParseAddr("185.220.101.1"))
	if !torInfo.IsTor {
		t.Fatalf("expected IsTor=true, got %+v", torInfo)
	}

	// VPN
	vpnInfo := eng.Lookup(netip.MustParseAddr("45.83.220.5"))
	if !vpnInfo.IsVPN {
		t.Fatalf("expected IsVPN=true, got %+v", vpnInfo)
	}

	// iCloud Private Relay
	relayInfo := eng.Lookup(netip.MustParseAddr("172.224.224.10"))
	if !relayInfo.IsPrivateRelay {
		t.Fatalf("expected IsPrivateRelay=true, got %+v", relayInfo)
	}

	// Spamhaus DROP
	threatInfo := eng.Lookup(netip.MustParseAddr("91.200.13.1"))
	if !threatInfo.IsThreat {
		t.Fatalf("expected IsThreat=true, got %+v", threatInfo)
	}

	// Anycast (1.1.1.1)
	anycastInfo := eng.Lookup(netip.MustParseAddr("1.1.1.1"))
	if !anycastInfo.IsAnycast {
		t.Fatalf("expected IsAnycast=true for 1.1.1.1, got %+v", anycastInfo)
	}

	// Bogon (RFC 1918 & CGNAT)
	if !IsBogon(netip.MustParseAddr("10.0.0.1")) || !IsBogon(netip.MustParseAddr("100.64.1.1")) {
		t.Fatalf("expected 10.0.0.1 and 100.64.1.1 to be bogons")
	}
	if IsBogon(netip.MustParseAddr("8.8.8.8")) {
		t.Fatalf("did not expect 8.8.8.8 to be a bogon")
	}
}
