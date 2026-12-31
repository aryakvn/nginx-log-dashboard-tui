package mmdb

import (
	"net/netip"
	"runtime"
	"testing"
)

// The test databases are the official MaxMind test files from
// https://github.com/maxmind/MaxMind-DB (test-data directory).
// Copyright (c) MaxMind, Inc., licensed under Apache-2.0 or MIT, at your option.

const (
	dbIPv4  = "testdata/MaxMind-DB-test-ipv4-24.mmdb"
	dbIPv6  = "testdata/MaxMind-DB-test-ipv6-32.mmdb"
	dbGeoCC = "testdata/GeoLite2-Country-Test.mmdb"
)

func TestParseIPv4(t *testing.T) {
	r, err := Open(dbIPv4)
	if err != nil {
		t.Fatal(err)
	}
	if r.recordBits != 24 || r.ipVersion != 4 || r.nodeCount == 0 {
		t.Fatalf("bad metadata: bits=%d ver=%d nodes=%d", r.recordBits, r.ipVersion, r.nodeCount)
	}
	// 1.1.1.1/32 is the first network in this database.
	v, err := r.Lookup(netip.MustParseAddr("1.1.1.1"))
	if err != nil {
		t.Fatalf("lookup 1.1.1.1: %v", err)
	}
	m, ok := v.(map[string]any)
	if !ok || m["ip"] != "1.1.1.1" {
		t.Fatalf("unexpected record for 1.1.1.1: %#v", v)
	}
	// 255.255.255.255 must not be in the DB.
	if _, err := r.Lookup(netip.MustParseAddr("255.255.255.255")); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for 255.255.255.255, got %v (%#v)", err, v)
	}
}

func TestParseIPv6(t *testing.T) {
	r, err := Open(dbIPv6)
	if err != nil {
		t.Fatal(err)
	}
	if r.recordBits != 32 || r.ipVersion != 6 {
		t.Fatalf("bad metadata: bits=%d ver=%d", r.recordBits, r.ipVersion)
	}
	// ::1:ffff:ffff is one of the networks in this database.
	v, err := r.Lookup(netip.MustParseAddr("::1:ffff:ffff"))
	if err != nil {
		t.Fatalf("lookup ::1:ffff:ffff: %v", err)
	}
	m, _ := v.(map[string]any)
	if m["ip"] != "::1:ffff:ffff" {
		t.Fatalf("unexpected record for ::1:ffff:ffff: %#v", v)
	}
}

func TestGeoLiteCountry(t *testing.T) {
	r, err := Open(dbGeoCC)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("database_type: %s, nodes: %d, bits: %d, ip_version: %d",
		r.databaseType, r.nodeCount, r.recordBits, r.ipVersion)
	if r.databaseType != "GeoLite2-Country" {
		t.Fatalf("unexpected database_type %q", r.databaseType)
	}
	// Well-known ranges from the MaxMind test database.
	for _, tc := range []struct {
		ip      string
		want    string
		wantErr error
	}{
		{"81.2.69.160", "GB", nil},
		{"81.2.69.192", "GB", nil},
		{"89.160.20.128", "SE", nil},
		{"216.160.83.56", "US", nil},
		{"203.0.113.0", "", ErrNotFound}, // documentation range
	} {
		got, err := r.LookupCountry(netip.MustParseAddr(tc.ip))
		if tc.wantErr != nil {
			if err != tc.wantErr {
				t.Errorf("%s: expected error %v, got %v", tc.ip, tc.wantErr, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.ip, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got country %q, want %q", tc.ip, got, tc.want)
		}
	}
	// IPv4 address encoded as IPv4-mapped IPv6 must resolve to the same record.
	cc, err := r.LookupCountry(netip.MustParseAddr("::ffff:81.2.69.160"))
	if err != nil || cc != "GB" {
		t.Errorf("IPv4-mapped lookup: got %q, err=%v; want GB", cc, err)
	}
}

// The tests below use hand-built records, so they run without the databases.

func mmdbString(s string) []byte { return append([]byte{2<<5 | byte(len(s))}, s...) }

func TestPointerUsesAllThreeSizeBits(t *testing.T) {
	const v = 1<<18 + 5 // needs the top bit of the 19-bit form
	buf := make([]byte, v+2048+16)
	buf[0], buf[1], buf[2] = 1<<5|1<<3|v>>16, v>>8&0xff, v&0xff
	copy(buf[v+2048:], mmdbString("US"))
	if got, err := (&decoder{buf: buf}).decode(0, 0); err != nil || got != "US" {
		t.Fatalf("got %#v, %v, want US", got, err)
	}
}

func TestCountryFallsBackToRegisteredCountry(t *testing.T) {
	buf := []byte{7<<5 | 1} // map with one pair
	buf = append(buf, mmdbString("registered_country")...)
	buf = append(buf, 7<<5|1)
	buf = append(buf, mmdbString("iso_code")...)
	buf = append(buf, mmdbString("DE")...)
	if got, err := (&Reader{buf: buf}).countryCode(0); err != nil || got != "DE" {
		t.Fatalf("got %q, %v, want DE", got, err)
	}
}

func TestCorruptDataIsRejected(t *testing.T) {
	for name, buf := range map[string][]byte{
		"pointer to itself":                {1 << 5, 0},
		"map with a pointer to itself":     {7<<5 | 1, 2<<5 | 1, 'a', 1 << 5, 0},
		"array with a pointer to itself":   {1, 11 - 7, 1 << 5, 0},
		"map of 16M pairs without data":    {7<<5 | 31, 0xff, 0xff, 0xff},
		"array of 16M values without data": {31, 11 - 7, 0xff, 0xff, 0xff},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := (&decoder{buf: buf}).decode(0, 0)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%s: got %#v, want an error", name, got)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
			t.Errorf("%s: allocated %d bytes", name, n)
		}
	}
}
