package redact

import (
	"net/url"
	"regexp"
)

// DoHURL returns the display form of a DNS-over-HTTPS endpoint. User info,
// query and fragment can contain credentials. Only standard paths are public.
func DoHURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "***"
	}
	path := u.EscapedPath()
	switch path {
	case "", "/", "/dns-query":
	default:
		path = "/***"
	}
	return u.Scheme + "://" + u.Host + path
}

var httpURLPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

// DoHText masks endpoint URLs in DNS errors and command transcripts.
func DoHText(s string) string {
	return httpURLPattern.ReplaceAllStringFunc(s, DoHURL)
}
