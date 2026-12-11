package attach

import (
	"slices"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// effectiveHostnames returns the hostnames a route serves on a listener, in
// the route's order. None means the two share no hostname. An empty
// hostname stands for any host.
func effectiveHostnames(listener string, route []gatewayv1.Hostname) []string {
	if len(route) == 0 {
		return []string{listener}
	}

	var hosts []string
	for _, hostname := range route {
		host, ok := intersect(listener, string(hostname))
		if ok && !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// intersect returns the narrower of two hostnames when one takes in the
// other. The schema holds both to lower case.
func intersect(left, right string) (string, bool) {
	switch {
	case left == "":
		return right, true
	case right == "", left == right:
		return left, true
	case covers(left, right):
		return right, true
	case covers(right, left):
		return left, true
	}
	return "", false
}

// covers reports whether a wildcard hostname takes in another hostname,
// wildcard or not. "*.example.com" covers "a.b.example.com" and
// "*.a.example.com", and neither "example.com" nor itself.
func covers(wildcard, host string) bool {
	suffix, ok := strings.CutPrefix(wildcard, "*")
	if !ok || !strings.HasPrefix(suffix, ".") {
		return false
	}
	host = strings.TrimPrefix(host, "*.")
	return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
}
