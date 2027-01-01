package main

import (
	"bytes"
	"fmt"
	"net"
	"regexp"
	"strings"
	"text/template"
)

const defaultUpstream = "127.0.0.1"

func validateServerNames(host string, serverNames []string) error {
	if len(serverNames) > 0 && host == "" {
		return fmt.Errorf("--server-name requires --host")
	}
	for _, name := range serverNames {
		literal := strings.TrimPrefix(name, "*.")
		if literal == "" {
			return fmt.Errorf("invalid server name %q: expected a literal name or leading wildcard", name)
		}
		for _, c := range literal {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' {
				continue
			}
			return fmt.Errorf("invalid server name %q: expected a literal name or leading wildcard", name)
		}
	}
	return nil
}

func renderProxyTemplate(host string, serverNames []string, upstreamHost string, upstreamPort int, ws bool) ([]byte, error) {
	if err := validateServerNames(host, serverNames); err != nil {
		return nil, err
	}
	t, err := template.ParseFS(templates, "templates/nginx.template")
	if err != nil {
		return nil, err
	}

	redirectHost := host
	if len(serverNames) == 0 {
		serverNames = []string{host}
	} else {
		redirectHost = "$host"
	}

	data := struct {
		Host         string
		ServerNames  string
		RedirectHost string
		UpstreamPort int
		UpstreamHost string
		WS           bool
	}{
		Host:         host,
		ServerNames:  strings.Join(serverNames, " "),
		RedirectHost: redirectHost,
		UpstreamPort: upstreamPort,
		UpstreamHost: upstreamHost,
		WS:           ws,
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var upstreamRe = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?$`)

func validateUpstreamHost(h string) error {
	ip := strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if upstreamRe.MatchString(h) || h != ip && strings.Contains(ip, ":") && net.ParseIP(ip) != nil {
		return nil
	}
	return fmt.Errorf("invalid upstream host %q", h)
}
