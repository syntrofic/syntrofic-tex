package references

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/dghubble/oauth1"
)

const zoteroAPI = "https://api.zotero.org"
const zoteroOAuth = "https://www.zotero.org/oauth"

var zoteroID = regexp.MustCompile(`^[0-9]{1,20}$`)
var zoteroEmptyEntry = regexp.MustCompile(`(?m)^@misc\{noauthor_notitle_nodate(?:-\d+)?,\r?\n\}\r?\n*`)

type zoteroProvider struct {
	client *http.Client
	base   string
	oauth  oauth1.Config
}

func newZotero(client *http.Client, settings OAuthClient, callback string) *zoteroProvider {
	return &zoteroProvider{
		client: client, base: zoteroAPI,
		oauth: oauth1.Config{
			ConsumerKey: settings.ID, ConsumerSecret: settings.Secret, CallbackURL: callback,
			Endpoint: oauth1.Endpoint{
				RequestTokenURL: zoteroOAuth + "/request",
				AuthorizeURL:    zoteroOAuth + "/authorize",
				AccessTokenURL:  zoteroOAuth + "/access",
			},
		},
	}
}

// The OAuth1 library signs the exchange. Supply the request context and bound
// its response before it parses the provider's form.
func (z *zoteroProvider) exchangeConfig(ctx context.Context) oauth1.Config {
	config := z.oauth
	client := *z.client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r.WithContext(ctx))
		if err != nil {
			return nil, errRemote
		}
		defer resp.Body.Close()
		body, err := readBounded(resp.Body, maxCredentialReply)
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	})
	config.HTTPClient = &client
	return config
}

func (z *zoteroProvider) start(ctx context.Context) (string, string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	config := z.exchangeConfig(ctx)
	token, secret, err := config.RequestToken()
	if err != nil || len(token) > 4096 || len(secret) > 4096 {
		return "", "", "", errRemote
	}
	redirect, err := config.AuthorizationURL(token)
	if err != nil {
		return "", "", "", errRemote
	}
	query := redirect.Query()
	query.Set("library_access", "1")
	query.Set("notes_access", "0")
	query.Set("write_access", "0")
	query.Set("all_groups", "read")
	redirect.RawQuery = query.Encode()
	return token, secret, redirect.String(), nil
}

func (z *zoteroProvider) complete(ctx context.Context, state, secret, verifier string) (account, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	config := z.exchangeConfig(ctx)
	_, key, err := config.AccessToken(state, secret, verifier)
	if err != nil || key == "" || len(key) > 4096 {
		return account{}, errRemote
	}
	source := account{Key: key}
	body, _, err := z.request(ctx, source, http.MethodGet, "/keys/current", nil, maxCredentialReply)
	if err != nil {
		return account{}, err
	}
	var metadata struct {
		ID json.Number `json:"userID"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil || !zoteroID.MatchString(metadata.ID.String()) {
		return account{}, errRemote
	}
	source.RemoteID = metadata.ID.String()
	return source, nil
}

func (z *zoteroProvider) request(ctx context.Context, source account, method, path string, query url.Values, limit int64) ([]byte, http.Header, error) {
	target := z.base + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	return providerRequest(ctx, z.client, method, target, http.Header{
		"Zotero-API-Version": {"3"},
		"Zotero-API-Key":     {source.Key},
	}, limit)
}

func (z *zoteroProvider) groups(ctx context.Context, source account) ([]group, error) {
	out := []group{}
	err := z.pages(ctx, source, "/users/"+source.RemoteID+"/groups", "", maxCredentialReply, func(body []byte) error {
		var entries []struct {
			ID   json.Number `json:"id"`
			Data struct {
				Name string `json:"name"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &entries); err != nil {
			return errRemote
		}
		for _, entry := range entries {
			id := entry.ID.String()
			if zoteroID.MatchString(id) {
				out = append(out, group{ID: id, Name: groupName(entry.Data.Name, id)})
			}
		}
		return nil
	})
	return out, err
}

func (z *zoteroProvider) export(ctx context.Context, source account, groupID, format string) ([]byte, error) {
	target := "/users/" + source.RemoteID + "/items"
	if groupID != "" {
		target = "/groups/" + groupID + "/items"
	}
	if format == "" {
		format = "bibtex"
	}
	var out []byte
	err := z.pages(ctx, source, target, format, maxBibliography, func(body []byte) error {
		return appendBibtex(&out, zoteroEmptyEntry.ReplaceAll(body, nil))
	})
	return out, err
}

func (z *zoteroProvider) pages(ctx context.Context, source account, path, format string, size int64, collect func([]byte) error) error {
	const pageSize = 100
	query := url.Values{"limit": {"100"}}
	if format != "" {
		query.Set("format", format)
	}
	for page := 0; page < maxPages; page++ {
		query.Set("start", strconv.Itoa(page*pageSize))
		body, headers, err := z.request(ctx, source, http.MethodGet, path, query, size)
		if err != nil {
			return err
		}
		if err := collect(body); err != nil {
			return err
		}
		total, _ := strconv.Atoi(headers.Get("Total-Results"))
		if (page+1)*pageSize >= total {
			return nil
		}
	}
	return errTooLarge
}

func (z *zoteroProvider) revoke(ctx context.Context, source account) {
	_, _, _ = z.request(ctx, source, http.MethodDelete, "/keys/current", nil, maxCredentialReply)
}

func groupName(name, id string) string {
	if name == "" {
		return "Group " + id
	}
	return name
}
