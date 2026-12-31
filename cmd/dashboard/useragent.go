package main

import "strings"

// User-agent classification as ClickHouse expressions over the stored
// user_agent column: no schema change, and rows ingested earlier are covered.
// Branch order matters (an iPad says "Mobile", a crawler says "Chrome").
//
// These expressions cost microseconds per row, so queries first GROUP BY
// user_agent and classify each distinct value once.
//
// Known limits: iPads on iPadOS 13+ send a Mac user agent and count as
// Desktop, and any client can fake its user agent.

func uaHas(needles ...string) string {
	return "multiSearchAnyCaseInsensitive(user_agent, ['" + strings.Join(needles, "', '") + "'])"
}

const (
	devDesktop = "Desktop"
	devMobile  = "Mobile"
	devTablet  = "Tablet"
	devTV      = "TV / console"
	devBot     = "Bot / crawler"
	devApp     = "App / script"
	devNone    = "No user agent"
)

var deviceSQL = "multiIf(" + strings.Join([]string{
	"user_agent IN ('', '-')", "'" + devNone + "'",
	// CUBOT is a phone brand
	uaHas("bot", "crawl", "spider", "slurp", "headless", "facebookexternalhit", "facebookcatalog", "meta-external",
		"mediapartners", "google-inspectiontool", "googleother", "feedfetcher", "bingpreview", "chatgpt-user",
		"claude-user", "perplexity", "cohere-ai", "whatsapp", "ia_archiver", "archive.org", "lighthouse", "pagespeed",
		"phantomjs", "puppeteer", "playwright", "selenium", "pingdom", "statuscake", "uptime", "site24x7", "datadog",
		"blackbox-exporter", "kube-probe", "healthchecker", "zgrab", "masscan", "nmap", "nikto", "sqlmap", "nuclei",
		"censys", "expanse", "internet-measurement", "wpscan", "dirbuster", "gobuster", "feroxbuster", "ffuf",
		"acunetix", "nessus", "qualys") + " AND NOT " + uaHas("cubot"), "'" + devBot + "'",
	uaHas("curl/", "wget", "python", "aiohttp", "httpx", "go-http-client", "java/", "okhttp", "apache-httpclient",
		"axios", "node-fetch", "undici", "libwww-perl", "ruby", "guzzle", "postman", "insomnia", "dart:io", "dart/",
		"powershell", "winhttp", "cfnetwork", "dalvik", "php/"), "'" + devApp + "'",
	uaHas("smart-tv", "smarttv", "web0s", "webos.tv", "appletv", "googletv", "android tv", "bravia", "hbbtv", "roku",
		"crkey", "aftb", "aftm", "afts", "aftt", "playstation", "xbox", "nintendo"), "'" + devTV + "'",
	uaHas("ipad", "kindle", "silk/", "playbook", "sm-t", "sm-x") + " OR (" + uaHas("tablet") + " AND NOT " + uaHas("windows nt") + ")",
	"'" + devTablet + "'",
	uaHas("mobile", "iphone", "ipod", "windows phone", "opera mini", "opera mobi", "blackberry", "bb10", "symbian", "kaios"),
	"'" + devMobile + "'",
	uaHas("android"), "'" + devTablet + "'", // Android tablets leave out "Mobile"
	uaHas("windows", "macintosh", "x11", "linux"), "'" + devDesktop + "'",
	"'Other'",
}, ", ") + ")"

// humanSQL: the user agent looks like a browser operated by a person.
var humanSQL = deviceSQL + " IN ('" + strings.Join([]string{devDesktop, devMobile, devTablet, devTV}, "', '") + "')"

var osSQL = "multiIf(" + strings.Join([]string{
	uaHas("windows phone"), "'Windows Phone'",
	uaHas("iphone", "ipad", "ipod"), "'iOS / iPadOS'",
	uaHas("android"), "'Android'",
	uaHas("windows"), "'Windows'",
	uaHas("macintosh"), "'macOS'",
	uaHas("x11; cros"), "'ChromeOS'",
	uaHas("linux", "x11"), "'Linux'",
	"'Other'",
}, ", ") + ")"

var browserSQL = "multiIf(" + strings.Join([]string{
	uaHas("edg/", "edga/", "edgios/", "edge/"), "'Edge'",
	uaHas("opr/", "opera"), "'Opera'",
	uaHas("samsungbrowser"), "'Samsung Internet'",
	uaHas("yabrowser"), "'Yandex Browser'",
	uaHas("ucbrowser"), "'UC Browser'",
	uaHas("vivaldi"), "'Vivaldi'",
	uaHas("duckduckgo", "ddg/"), "'DuckDuckGo'",
	uaHas("instagram"), "'Instagram (in-app)'",
	uaHas("fban", "fbav", "fb_iab"), "'Facebook (in-app)'",
	uaHas("firefox/", "fxios/"), "'Firefox'",
	uaHas("msie", "trident/"), "'Internet Explorer'",
	uaHas("chrome/", "crios/", "chromium/"), "'Chrome'",
	uaHas("safari/"), "'Safari'",
	"'Other'",
}, ", ") + ")"

// agentSQL names an automated client: the token that says it is a bot, else
// the first product name ("curl/8.4.0" is "curl").
var agentSQL = `multiIf(user_agent IN ('', '-'), '(no user agent)',
	(extract(user_agent, '(?i)([a-z0-9_.-]*(?:bot|crawl|spider|slurp|headless|externalhit|external-|externalagent|inspect|lighthouse|zgrab|masscan|nuclei|sqlmap|nikto|nmap)[a-z0-9_-]*)') AS bot_token) != '', bot_token,
	(extract(user_agent, '^([^/ ;(,]+)') AS product) NOT IN ('', 'Mozilla'), product,
	'Other')`
