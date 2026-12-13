package httpapp

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const defaultMaxJSONBytes = 1 << 20

var (
	ErrInvalidOrigin  = errors.New("public origin must be an absolute URL without path, query or credentials")
	ErrInsecureOrigin = errors.New("public origin requires HTTPS outside loopback")
)

// WriteJSON writes an application/json response with nosniff and status code.
func WriteJSON(w http.ResponseWriter, status int, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, err = w.Write(append(encoded, '\n'))
	return err
}

// ReadJSON decodes a single JSON object/value bounded by maxBytes, rejecting trailing tokens.
func ReadJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSONBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// PublicOrigin validates an external public site origin used for OAuth callbacks.
func PublicOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "#") {
		return "", ErrInvalidOrigin
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
		return "", ErrInvalidOrigin
	}
	if portText := u.Port(); portText != "" {
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return "", ErrInvalidOrigin
		}
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()))) {
		return "", ErrInsecureOrigin
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ClientIP extracts the client IP address from r. When SYNTROFIC_TEX_TRUST_PROXY
// is "true", all X-Forwarded-For header values are scanned from right to left so
// client-prepended headers cannot spoof the address appended by the reverse proxy.
func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if os.Getenv("SYNTROFIC_TEX_TRUST_PROXY") == "true" {
		if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
			var fallback string
			for i := len(values) - 1; i >= 0; i-- {
				parts := strings.Split(values[i], ",")
				for j := len(parts) - 1; j >= 0; j-- {
					addr, err := netip.ParseAddr(strings.TrimSpace(parts[j]))
					if err != nil {
						continue
					}
					addr = addr.Unmap()
					if !isInternalProxyAddr(addr) {
						return addr.String()
					}
					if fallback == "" {
						fallback = addr.String()
					}
				}
			}
			if fallback != "" {
				return fallback
			}
		}
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			if addr, err := netip.ParseAddr(realIP); err == nil {
				return addr.Unmap().String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if len(host) > 64 {
		return host[:64]
	}
	return host
}

func isInternalProxyAddr(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsUnspecified()
}
