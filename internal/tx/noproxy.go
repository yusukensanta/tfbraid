package tx

import (
	"net"
	"net/netip"
	"strings"
)

// The engine of an observed plan keeps the NO_PROXY of the job: it says which
// hosts the job reaches directly, among them the ones that give it its
// credentials. Where it says so of a host of a service that is decoded, the
// proxy cannot see what is read there.

// decodedDomains are the domains of the hosts that the proxy intercepts.
var decodedDomains = []string{"amazonaws.com", "amazonaws.com.cn", "api.aws"}

// noProxyHides reports whether a value of NO_PROXY keeps a host of S3, IAM,
// EC2, or STS away from the proxy. It reads the value as Go does
// (golang.org/x/net/http/httpproxy), which the engine and its provider are
// written in. decoded says whether the calls to a host are decoded.
func noProxyHides(value string, decoded func(host string) bool) bool {
	for _, entry := range strings.Split(value, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "*" {
			return true
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue // of addresses, and a service is asked for by its name
		}
		host, port, err := net.SplitHostPort(entry)
		if err != nil {
			host, port = entry, ""
		}
		host = strings.TrimPrefix(strings.TrimPrefix(host, "*"), ".")
		if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil || host == "" || port != "" && port != "443" {
			continue
		}
		for _, domain := range decodedDomains {
			// The domain itself, or one above it: every host is under it.
			if domain == host || strings.HasSuffix(domain, "."+host) {
				return true
			}
		}
		// One below: a host of a service, or a region, under which S3 has one.
		if decoded(host) || decoded("s3."+host) {
			return true
		}
	}
	return false
}
