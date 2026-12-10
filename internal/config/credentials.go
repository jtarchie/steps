package config

// The load-time rules every credentialed source shares: a secret is named by an environment variable, never written in, and travels only over https or to a loopback host.

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// envVarPattern is what a plausible environment variable name looks like.
var envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`) //nolint:gochecknoglobals // compiled once, read-only

// validateEnvName refuses a source.<field> that is not an environment variable name, the likeliest mistake being the secret itself; empty is the caller's to allow or refuse. holding is what the variable holds ("the token"), "" to leave it unsaid.
func validateEnvName(field, name, holding string) error {
	if name == "" || envVarPattern.MatchString(name) {
		return nil
	}

	if holding != "" {
		holding = " holding " + holding
	}

	return fmt.Errorf("source.%s must be the NAME of an environment variable%s, not %q — a literal would be hashed into state.db in cleartext", field, holding, name)
}

// validateEndpoint refuses a source.<field> that is not an http(s) URL, and plain http to anything but a loopback host, so a credential never travels in cleartext. example is the default the message points at.
func validateEndpoint(field, endpoint, example string) error {
	if endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return fmt.Errorf("source.%s must be an http(s) URL such as %s, not %q", field, example, endpoint)
		}

		if parsed.Scheme == "http" && !IsLoopbackHost(parsed.Hostname()) {
			return fmt.Errorf("source.%s: http is only accepted for a loopback host, and %q is not one — the token (token_env) would travel in cleartext; use an https URL", field, endpoint)
		}
	}

	return nil
}

// IsLoopbackHost is true for localhost and any 127.0.0.0/8 or ::1 literal; url.Hostname() has already stripped brackets, port and userinfo.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}
