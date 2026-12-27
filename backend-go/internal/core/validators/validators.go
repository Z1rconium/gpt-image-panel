package validators

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// BlockedHostnames matches backend/app/core/validators.py BLOCKED_HOSTNAMES.
var BlockedHostnames = map[string]bool{
	"localhost":                true,
	"localhost.localdomain":    true,
	"metadata.google.internal": true,
	"metadata.google.com":      true,
	"169.254.169.254":          true,
	"metadata.azure.com":       true,
	"metadata.internal":        true,
	"detectportal.safari.com":  true,
	"captive.apple.com":        true,
}

var nonGlobalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// SplitAllowlist splits an allowlist string into trimmed non-empty entries.
func SplitAllowlist(value, separators string) []string {
	if separators == "" {
		separators = ",;"
	}
	text := value
	if strings.Contains(separators, ";") {
		text = strings.ReplaceAll(text, ";", ",")
	}
	var out []string
	for _, part := range strings.Split(text, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// IsPrivateIP returns true if ipStr is invalid, non-global, private, loopback, link-local, or reserved.
func IsPrivateIP(ipStr string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return true
	}
	for _, p := range nonGlobalPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// NormalizeWebhookURL validates and normalizes an optional HTTPS webhook URL.
func NormalizeWebhookURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", err
	}
	if strings.ToLower(u.Scheme) != "https" {
		return "", fmt.Errorf("Webhook URL must use https://")
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("Webhook URL must include a hostname")
	}
	out := url.URL{
		Scheme:   "https",
		User:     u.User,
		Host:     u.Host,
		Path:     u.Path,
		RawPath:  u.RawPath,
		RawQuery: u.RawQuery,
		Fragment: u.Fragment,
	}
	return out.String(), nil
}

// NormalizeSocks5ProxyURL validates and normalizes an optional socks5:// proxy URL.
func NormalizeSocks5ProxyURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", err
	}
	if strings.ToLower(u.Scheme) != "socks5" {
		return "", fmt.Errorf("SOCKS5 proxy URL must use socks5://")
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("SOCKS5 proxy URL must include a hostname")
	}
	portStr := u.Port()
	if portStr == "" {
		// Check if host had an invalid port like ":abc"
		if strings.Contains(u.Host, ":") && !strings.HasSuffix(u.Host, "]") {
			return "", fmt.Errorf("SOCKS5 proxy URL must include a valid port")
		}
		return "", fmt.Errorf("SOCKS5 proxy URL must include a port")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("SOCKS5 proxy URL must not include query strings or fragments")
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("SOCKS5 proxy URL must not include a path")
	}
	out := url.URL{
		Scheme: "socks5",
		User:   u.User,
		Host:   u.Host,
	}
	return out.String(), nil
}

func normalizeHTTPSBaseURL(raw, label string, allowEmpty bool) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		if allowEmpty {
			return "", nil
		}
		return "", fmt.Errorf("%s must not be empty", label)
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("%s must include a valid port", label)
	}
	if portStr := parsed.Port(); portStr != "" {
		if _, err := parsePortStrict(portStr); err != nil {
			return "", fmt.Errorf("%s must include a valid port", label)
		}
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return "", fmt.Errorf("%s must use https://", label)
	}
	hostname := parsed.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("%s must include a hostname", label)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%s must not include username or password", label)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s must not include query strings or fragments", label)
	}
	hostname = strings.ToLower(hostname)
	host := hostname
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		host = "[" + hostname + "]"
	}
	if portStr := parsed.Port(); portStr != "" {
		host += ":" + portStr
	}
	path := strings.TrimRight(parsed.Path, "/")
	out := url.URL{
		Scheme: "https",
		Host:   host,
		Path:   path,
	}
	return out.String(), nil
}

func parsePortStrict(portStr string) (int, error) {
	var p int
	if _, err := fmt.Sscanf(portStr, "%d", &p); err != nil || p < 0 || p > 65535 {
		return 0, fmt.Errorf("invalid port")
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return 0, fmt.Errorf("invalid port")
		}
	}
	return p, nil
}

// ValidateR2EndpointURL validates an R2 endpoint URL and optionally verifies public DNS resolution.
func ValidateR2EndpointURL(ctx context.Context, raw string, resolveDNS bool, lookupIPs func(context.Context, string) ([]string, error)) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("R2 endpoint URL must include a valid port")
	}
	if portStr := parsed.Port(); portStr != "" {
		if _, err := parsePortStrict(portStr); err != nil {
			return fmt.Errorf("R2 endpoint URL must include a valid port")
		}
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return fmt.Errorf("R2 endpoint URL must use https://")
	}
	rawHost := parsed.Hostname()
	if rawHost == "" {
		return fmt.Errorf("R2 endpoint URL must include a hostname")
	}
	if parsed.User != nil {
		return fmt.Errorf("R2 endpoint URL must not include username or password")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("R2 endpoint URL must not include query strings or fragments")
	}
	hostname := strings.TrimRight(strings.ToLower(rawHost), ".")
	if BlockedHostnames[hostname] {
		return fmt.Errorf("R2 endpoint hostname '%s' is not allowed", hostname)
	}
	if _, err := netip.ParseAddr(hostname); err == nil {
		return fmt.Errorf("R2 endpoint URL must use a hostname, not an IP address")
	}
	if resolveDNS {
		var ips []string
		if lookupIPs != nil {
			ips, err = lookupIPs(ctx, hostname)
		} else {
			addrs, lerr := net.DefaultResolver.LookupIPAddr(ctx, hostname)
			if lerr == nil {
				for _, a := range addrs {
					ips = append(ips, a.IP.String())
				}
			}
			err = lerr
		}
		if err != nil {
			// Match Python socket.getaddrinfo gaierror -> empty list
			ips = nil
		}
		var formatted []string
		hasPrivate := false
		for _, ip := range ips {
			formatted = append(formatted, fmt.Sprintf("'%s'", ip))
			if IsPrivateIP(ip) {
				hasPrivate = true
			}
		}
		if hasPrivate {
			return fmt.Errorf("R2 endpoint hostname '%s' resolves to private/internal IP(s): %s", hostname, strings.Join(formatted, ", "))
		}
	}
	return nil
}

// NormalizeR2EndpointURL validates and normalizes an optional R2 endpoint URL without DNS lookup.
func NormalizeR2EndpointURL(raw string) (string, error) {
	normalized, err := normalizeHTTPSBaseURL(raw, "R2 endpoint URL", true)
	if err != nil || normalized == "" {
		return normalized, err
	}
	if err := ValidateR2EndpointURL(context.Background(), normalized, false, nil); err != nil {
		return "", err
	}
	return normalized, nil
}

func validatePublicDNSResolution(
	ctx context.Context,
	hostname string,
	privateIPErrorPrefix string,
	lookupIPs func(context.Context, string) ([]string, error),
) error {
	var ips []string
	var err error
	if lookupIPs != nil {
		ips, err = lookupIPs(ctx, hostname)
	} else {
		addrs, lerr := net.DefaultResolver.LookupIPAddr(ctx, hostname)
		if lerr == nil {
			for _, a := range addrs {
				ips = append(ips, a.IP.String())
			}
		}
		err = lerr
	}
	if err != nil {
		return fmt.Errorf("%s '%s' DNS lookup failed: %w", privateIPErrorPrefix, hostname, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("%s '%s' DNS resolution returned no results", privateIPErrorPrefix, hostname)
	}
	var formatted []string
	hasPrivate := false
	for _, ip := range ips {
		formatted = append(formatted, fmt.Sprintf("'%s'", ip))
		if IsPrivateIP(ip) {
			hasPrivate = true
		}
	}
	if hasPrivate {
		return fmt.Errorf("%s '%s' resolves to private/internal IP(s): %s", privateIPErrorPrefix, hostname, strings.Join(formatted, ", "))
	}
	return nil
}

func validateURLBase(
	ctx context.Context,
	raw string,
	schemeErr string,
	missingHostErr string,
	blockedHostPrefix string,
	privateIPPrefix string,
	rejectUserinfo bool,
	rejectQueryFragment bool,
	lookupIPs func(context.Context, string) ([]string, error),
) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s", missingHostErr)
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return fmt.Errorf("%s", schemeErr)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("%s", missingHostErr)
	}
	if rejectUserinfo && parsed.User != nil {
		return fmt.Errorf("URL must not include username or password")
	}
	if rejectQueryFragment && (parsed.RawQuery != "" || parsed.Fragment != "") {
		return fmt.Errorf("URL must not include query strings or fragments")
	}
	normalizedHost := strings.ToLower(host)
	if BlockedHostnames[normalizedHost] {
		return fmt.Errorf("%s '%s' is not allowed", blockedHostPrefix, normalizedHost)
	}
	return validatePublicDNSResolution(ctx, normalizedHost, privateIPPrefix, lookupIPs)
}

// NormalizeUpstreamBaseURL validates and normalizes an HTTPS upstream API base URL.
func NormalizeUpstreamBaseURL(raw string) (string, error) {
	return normalizeHTTPSBaseURL(raw, "API URL", false)
}

// ValidateUpstreamURL checks that raw is a safe public HTTPS upstream URL.
func ValidateUpstreamURL(ctx context.Context, raw string, allowQuery bool, lookupIPs func(context.Context, string) ([]string, error)) error {
	if allowQuery {
		if u, err := url.Parse(raw); err == nil && u.Fragment != "" {
			return fmt.Errorf("Upstream request URL must not include fragments")
		}
	}
	return validateURLBase(
		ctx,
		raw,
		"Only HTTPS URLs are allowed for upstream API",
		"Invalid URL: no hostname",
		"Hostname",
		"Hostname",
		true,
		!allowQuery,
		lookupIPs,
	)
}

// ValidateImageURL checks that raw is a safe public HTTPS image download URL.
func ValidateImageURL(ctx context.Context, raw string, lookupIPs func(context.Context, string) ([]string, error)) error {
	return validateURLBase(
		ctx,
		raw,
		"Only HTTPS URLs are allowed for image URLs",
		"Invalid URL: no hostname",
		"Hostname",
		"Image URL hostname",
		false,
		false,
		lookupIPs,
	)
}

// ValidateWebhookURL checks that raw is a safe public HTTPS webhook callback URL.
func ValidateWebhookURL(ctx context.Context, raw string, lookupIPs func(context.Context, string) ([]string, error)) error {
	return validateURLBase(
		ctx,
		raw,
		"Only HTTPS URLs are allowed for webhook callbacks",
		"Invalid webhook URL: no hostname",
		"Webhook hostname",
		"Webhook hostname",
		false,
		false,
		lookupIPs,
	)
}
