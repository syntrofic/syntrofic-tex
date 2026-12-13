package references

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func providerRequest(ctx context.Context, client *http.Client, method, target string, headers http.Header, limit int64) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, nil, errRemote
	}
	req.Header = headers
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, errRemote
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, nil, errReconnect
	case http.StatusTooManyRequests:
		return nil, nil, errRateLimited
	case http.StatusOK, http.StatusNoContent:
	default:
		return nil, nil, errRemote
	}
	body, err := readBounded(resp.Body, limit)
	return body, resp.Header, err
}

func readBounded(reader io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, errRemote
	}
	if int64(len(body)) > limit {
		return nil, errTooLarge
	}
	return body, nil
}

func appendBibtex(out *[]byte, body []byte) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if len(*out)+len(body)+1 > maxBibliography {
		return errTooLarge
	}
	*out = append(*out, body...)
	*out = append(*out, '\n')
	return nil
}

var nextLink = regexp.MustCompile(`(?i)<([^>]+)>\s*;\s*rel\s*=\s*"?next"?(?:\s*[,;]|\s*$)`)

func nextPage(current, header string) (string, error) {
	match := nextLink.FindStringSubmatch(header)
	if len(match) == 0 {
		return "", nil
	}
	previous, err := url.Parse(current)
	if err != nil {
		return "", errRemote
	}
	next, err := previous.Parse(match[1])
	if err != nil || next.Scheme != previous.Scheme || next.Host != previous.Host ||
		next.Path != previous.Path || next.User != nil || next.Fragment != "" || next.String() == current {
		return "", errRemote
	}
	return next.String(), nil
}
