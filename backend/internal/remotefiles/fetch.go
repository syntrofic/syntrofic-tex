// Package remotefiles downloads files supplied by a user or an import link.
package remotefiles

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	ErrAddress     = errors.New("the source must be a public HTTP or HTTPS address")
	ErrUnavailable = errors.New("the file could not be downloaded")
	ErrTooLarge    = errors.New("the downloaded file exceeds the size limit")
)

var client = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		Proxy:                  nil,
		DialContext:            dialPublic,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  15 * time.Second,
		IdleConnTimeout:        45 * time.Second,
		MaxIdleConns:           20,
		MaxIdleConnsPerHost:    2,
		MaxResponseHeaderBytes: 32 << 10,
	},
	CheckRedirect: func(request *http.Request, previous []*http.Request) error {
		if len(previous) >= 5 || !validURL(request.URL) {
			return ErrAddress
		}
		request.Header.Del("Referer")
		return nil
	},
}

// Fetch accepts an absolute HTTP(S) address and a maximum response body size.
func Fetch(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	address, err := url.Parse(rawURL)
	if err != nil || !validURL(address) {
		return nil, ErrAddress
	}
	if maxBytes < 0 {
		return nil, ErrTooLarge
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return nil, ErrAddress
	}
	response, err := client.Do(request)
	if errors.Is(err, ErrAddress) {
		return nil, ErrAddress
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, ErrUnavailable
	}
	if response.ContentLength > maxBytes {
		return nil, ErrTooLarge
	}
	body := &io.LimitedReader{R: response.Body, N: maxBytes}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, ErrUnavailable
	}
	if body.N == 0 {
		var extra [1]byte
		if n, err := io.ReadFull(response.Body, extra[:]); n != 0 {
			return nil, ErrTooLarge
		} else if !errors.Is(err, io.EOF) {
			return nil, ErrUnavailable
		}
	}
	return data, nil
}

// ValidPublicTarget reports whether rawURL is a syntactically valid public
// HTTP(S) target excluding private, loopback, CGNAT, single-label, and
// non-canonical numeric IPv4 forms, without consulting local host allowlists.
func ValidPublicTarget(rawURL string) bool {
	address, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return validTargetURL(address, false)
}

func validURL(address *url.URL) bool {
	return validTargetURL(address, true)
}

func validTargetURL(address *url.URL, allowExtra bool) bool {
	if address == nil || address.Opaque != "" || address.User != nil || address.Hostname() == "" ||
		address.Scheme != "http" && address.Scheme != "https" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(address.Hostname()), ".")
	if allowExtra && allowedExtraHost(host) {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicAddress(ip)
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	return !numericOrHexFinalLabel(host)
}

func numericOrHexFinalLabel(host string) bool {
	idx := strings.LastIndexByte(host, '.')
	label := host
	if idx >= 0 {
		label = host[idx+1:]
	}
	if label == "" || strings.HasPrefix(label, "0x") {
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

func allowedExtraHost(host string) bool {
	raw := os.Getenv("SYNTROFIC_TEX_LINKED_URL_ALLOWED_HOSTS")
	if raw == "" || host == "" {
		return false
	}
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(entry)), ".")
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, ".") {
			if strings.HasSuffix(host, entry) {
				return true
			}
			continue
		}
		if host == entry {
			return true
		}
	}
	return false
}

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrAddress
	}
	allowNonPublic := allowedExtraHost(strings.TrimSuffix(strings.ToLower(host), "."))
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, ErrUnavailable
	}
	// Dial the verified numeric address, keeping DNS out of the connect path.
	// The HTTP transport still validates HTTPS certificates for the original host.
	dial := &net.Dialer{Timeout: 5 * time.Second}
	lastError := ErrAddress
	for _, ip := range addresses {
		if !allowNonPublic && !publicAddress(ip) {
			continue
		}
		conn, err := dial.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastError = ErrUnavailable
	}
	return nil, lastError
}

var ipv6Global = netip.MustParsePrefix("2000::/3")

// Only Internet destinations are eligible, excluding IANA special-purpose ranges.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func publicAddress(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !ipv6Global.Contains(ip) {
		return false
	}
	for _, network := range specialNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}
