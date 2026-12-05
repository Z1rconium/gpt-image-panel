package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// probeTimeout bounds both the TCP connect and the status-line read. The shim
// speaks HTTP/1.1 on a plain loopback socket instead of linking net/http: the
// binary ships in the runtime image, where the HTTP client stack (TLS, x509,
// h2) is the single largest chunk of its size and the only thing it ever did
// was a `GET /health`.
const probeTimeout = 5 * time.Second

var (
	urlopenRe = regexp.MustCompile(`urllib\.request\.urlopen\s*\(\s*['"]([^'"]+)['"]`)
)

func resolveDefaultPort(getenv func(string) string) string {
	if getenv == nil {
		return "9090"
	}
	raw := strings.TrimSpace(getenv("GRANIAN_PORT"))
	if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 {
		return strconv.Itoa(p)
	}
	return "9090"
}

func parseLegacyHealthcheckArgs(args []string, getenv func(string) string) (string, error) {
	if len(args) != 2 || args[0] != "-c" {
		return "", fmt.Errorf("python runtime was removed in v3.0.0; only legacy healthcheck `-c \"import urllib.request; urllib.request.urlopen('http://localhost:9090/health')\"` is supported")
	}
	script := args[1]
	if !strings.Contains(script, "urllib.request") {
		return "", fmt.Errorf("python runtime was removed in v3.0.0; unsupported python -c command")
	}
	m := urlopenRe.FindStringSubmatch(script)
	if len(m) != 2 {
		return "", fmt.Errorf("python runtime was removed in v3.0.0; unsupported healthcheck command")
	}
	parsed, err := url.Parse(strings.TrimSpace(m[1]))
	if err != nil || parsed.Scheme != "http" {
		return "", fmt.Errorf("unsupported healthcheck URL %q", m[1])
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return "", fmt.Errorf("healthcheck shim only permits loopback hosts, got %q", parsed.Hostname())
	}
	if parsed.Path != "/health" {
		return "", fmt.Errorf("healthcheck shim only permits /health path, got %q", parsed.Path)
	}
	port := parsed.Port()
	if port == "" {
		port = resolveDefaultPort(getenv)
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port) + "/health", nil
}

// probeHealth performs the single GET the legacy healthcheck expressed and
// returns the HTTP status code.
func probeHealth(targetURL string) (int, error) {
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return 0, err
	}
	conn, err := net.DialTimeout("tcp", parsed.Host, probeTimeout)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(probeTimeout)); err != nil {
		return 0, err
	}
	request := "GET " + parsed.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + parsed.Host + "\r\n" +
		"Connection: close\r\n" +
		"User-Agent: gpt-image-panel-python-shim\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		return 0, err
	}
	statusLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return 0, err
	}
	// A response looks like "HTTP/1.1 200 OK\r\n".
	fields := strings.SplitN(strings.TrimSpace(statusLine), " ", 3)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, fmt.Errorf("unexpected status line %q", strings.TrimSpace(statusLine))
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("unexpected status code in %q", strings.TrimSpace(statusLine))
	}
	return code, nil
}

func run(args []string, getenv func(string) string, stderr io.Writer) int {
	targetURL, err := parseLegacyHealthcheckArgs(args, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	fmt.Fprintln(stderr, "DEPRECATION: python healthcheck shim is deprecated and will be removed in a future release; update HEALTHCHECK to `/usr/local/bin/gpt-image-panel healthcheck`")
	code, err := probeHealth(targetURL)
	if err != nil {
		fmt.Fprintf(stderr, "healthcheck request failed: %v\n", err)
		return 1
	}
	if code != 200 {
		fmt.Fprintf(stderr, "healthcheck returned status %d\n", code)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stderr))
}
