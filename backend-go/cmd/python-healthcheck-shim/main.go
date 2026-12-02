package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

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
	return fmt.Sprintf("http://%s/health", net.JoinHostPort("127.0.0.1", port)), nil
}

func run(args []string, getenv func(string) string, stderr io.Writer, client *http.Client) int {
	targetURL, err := parseLegacyHealthcheckArgs(args, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	fmt.Fprintln(stderr, "DEPRECATION: python healthcheck shim is deprecated and will be removed in a future release; update HEALTHCHECK to `/usr/local/bin/gpt-image-panel healthcheck`")
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Get(targetURL)
	if err != nil {
		fmt.Fprintf(stderr, "healthcheck request failed: %v\n", err)
		return 1
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "healthcheck returned status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stderr, nil))
}
