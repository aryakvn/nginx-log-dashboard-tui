package main

import (
	_ "embed"
	"strings"
)

// iso3166.tab comes from the public-domain tz database (code<TAB>name).
//
//go:embed iso3166.tab
var iso3166 string

var countryNames = func() map[string]string {
	m := map[string]string{"XK": "Kosovo"} // used by GeoLite2, not in ISO 3166
	for _, l := range strings.Split(iso3166, "\n") {
		if cc, name, ok := strings.Cut(l, "\t"); ok && !strings.HasPrefix(l, "#") {
			m[cc] = name
		}
	}
	return m
}()

// countryLabel is "DE Germany"; rows without a GeoIP match are "unknown".
func countryLabel(cc string) string {
	if cc == "" {
		return "unknown"
	}
	return strings.TrimSpace(cc + " " + countryNames[cc])
}
