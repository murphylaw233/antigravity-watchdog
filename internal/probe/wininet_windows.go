//go:build windows

package probe

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const internetSettingsSubkey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

// ReadUserProxyFromHKU reads WinINET system proxy configuration from
// HKEY_USERS\<userSID>\Software\Microsoft\Windows\CurrentVersion\Internet Settings.
// Returns (nil, nil) when ProxyEnable != 1 or ProxyServer is empty.
func ReadUserProxyFromHKU(userSID string) (*url.URL, error) {
	sid := strings.TrimSpace(userSID)
	if sid == "" {
		return nil, errors.New("user SID must not be empty")
	}

	keyPath := sid + `\` + internetSettingsSubkey
	key, err := registry.OpenKey(registry.USERS, keyPath, registry.QUERY_VALUE)
	if err != nil {
		return nil, fmt.Errorf("open HKU internet settings for %q: %w", sid, err)
	}
	defer key.Close()

	return interpretWinINETSettings(
		func(name string) (uint64, error) {
			val, _, err := key.GetIntegerValue(name)
			return val, err
		},
		func(name string) (string, error) {
			val, _, err := key.GetStringValue(name)
			return val, err
		},
	)
}

func interpretWinINETSettings(
	readInt func(name string) (uint64, error),
	readStr func(name string) (string, error),
) (*url.URL, error) {
	enabled, err := readInt("ProxyEnable")
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read ProxyEnable: %w", err)
	}
	if enabled != 1 {
		return nil, nil
	}

	proxyServer, err := readStr("ProxyServer")
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read ProxyServer: %w", err)
	}

	return ParseWinINETProxyServer(proxyServer)
}

// ParseWinINETProxyServer parses a Windows WinINET ProxyServer string such as
// "127.0.0.1:7890" or "http=127.0.0.1:8080;https=127.0.0.1:8443" into a proxy URL.
func ParseWinINETProxyServer(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	if !strings.Contains(trimmed, "=") && !strings.Contains(trimmed, ";") {
		return parseProxyEndpoint(trimmed, "http")
	}

	byProto := make(map[string]string)
	for _, part := range strings.Split(trimmed, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			if _, exists := byProto[""]; !exists {
				byProto[""] = part
			}
			continue
		}
		proto := strings.ToLower(strings.TrimSpace(part[:eq]))
		addr := strings.TrimSpace(part[eq+1:])
		if proto != "" && addr != "" {
			byProto[proto] = addr
		}
	}

	// WinINET "https=host:port" specifies an HTTP CONNECT proxy for HTTPS traffic
	// unless an explicit scheme (e.g. https://) was provided.
	for _, candidate := range []struct {
		key    string
		scheme string
	}{
		{key: "https", scheme: "http"},
		{key: "http", scheme: "http"},
		{key: "", scheme: "http"},
		{key: "socks", scheme: "socks5"},
	} {
		if addr, ok := byProto[candidate.key]; ok {
			return parseProxyEndpoint(addr, candidate.scheme)
		}
	}

	return nil, fmt.Errorf("no usable HTTP/HTTPS/SOCKS proxy entry in %q", raw)
}

func parseProxyEndpoint(addr, defaultScheme string) (*url.URL, error) {
	cleaned := strings.TrimSpace(addr)
	if cleaned == "" {
		return nil, nil
	}
	if !strings.Contains(cleaned, "://") {
		cleaned = defaultScheme + "://" + cleaned
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return nil, fmt.Errorf("parse proxy URL %q: %w", addr, err)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("proxy URL %q has empty host", addr)
	}
	return parsed, nil
}
