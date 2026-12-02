package references

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"golang.org/x/oauth2"
)

const mendeleyAPI = "https://api.mendeley.com"

var mendeleyGroupID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

type mendeleyProvider struct {
	client *http.Client
	base   string
	oauth  oauth2.Config
}

func newMendeley(client *http.Client, settings OAuthClient, callback string) *mendeleyProvider {
	return &mendeleyProvider{
		client: client, base: mendeleyAPI,
		oauth: oauth2.Config{
			ClientID: settings.ID, ClientSecret: settings.Secret, RedirectURL: callback,
			Scopes: []string{"all"},
			Endpoint: oauth2.Endpoint{
				AuthURL:   mendeleyAPI + "/oauth/authorize",
				TokenURL:  mendeleyAPI + "/oauth/token",
				AuthStyle: oauth2.AuthStyleInHeader,
			},
		},
	}
}

func (m *mendeleyProvider) start(context.Context) (string, string, string, error) {
	state := oauth2.GenerateVerifier()
	return state, "", m.oauth.AuthCodeURL(state), nil
}

func (m *mendeleyProvider) complete(ctx context.Context, _, _, code string) (account, error) {
	token, err := m.oauth.Exchange(context.WithValue(ctx, oauth2.HTTPClient, m.client), code)
	return m.accountFromToken(token, err)
}

func (m *mendeleyProvider) refresh(ctx context.Context, source account) (account, error) {
	if source.Refresh == "" {
		return account{}, errReconnect
	}
	token, err := m.oauth.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, m.client), &oauth2.Token{
		RefreshToken: source.Refresh,
	}).Token()
	return m.accountFromToken(token, err)
}

func (*mendeleyProvider) accountFromToken(token *oauth2.Token, err error) (account, error) {
	if err != nil {
		var rejected *oauth2.RetrieveError
		if errors.As(err, &rejected) && (rejected.ErrorCode == "invalid_grant" ||
			rejected.Response != nil && (rejected.Response.StatusCode == http.StatusUnauthorized || rejected.Response.StatusCode == http.StatusForbidden)) {
			return account{}, errReconnect
		}
		return account{}, errRemote
	}
	if token == nil || token.AccessToken == "" || len(token.AccessToken) > 8192 || len(token.RefreshToken) > 8192 {
		return account{}, errRemote
	}
	if token.Expiry.IsZero() {
		token.Expiry = time.Now().Add(time.Hour)
	}
	return account{Key: token.AccessToken, Refresh: token.RefreshToken, ExpiresAt: token.Expiry}, nil
}

func (m *mendeleyProvider) groups(ctx context.Context, source account) ([]group, error) {
	out := []group{}
	err := m.pages(ctx, source, m.base+"/groups?type=all", "application/vnd.mendeley-group.1+json", maxCredentialReply, func(body []byte) error {
		var rows []group
		if err := json.Unmarshal(body, &rows); err != nil {
			return errRemote
		}
		for _, row := range rows {
			if mendeleyGroupID.MatchString(row.ID) {
				row.Name = groupName(row.Name, row.ID)
				out = append(out, row)
			}
		}
		return nil
	})
	return out, err
}

func (m *mendeleyProvider) export(ctx context.Context, source account, groupID, _ string) ([]byte, error) {
	query := url.Values{"view": {"bib"}, "limit": {"100"}}
	if groupID != "" {
		query.Set("group_id", groupID)
	}
	var out []byte
	err := m.pages(ctx, source, m.base+"/documents?"+query.Encode(), "application/x-bibtex", maxBibliography, func(body []byte) error {
		return appendBibtex(&out, body)
	})
	return out, err
}

func (m *mendeleyProvider) pages(ctx context.Context, source account, target, contentType string, size int64, collect func([]byte) error) error {
	headers := http.Header{"Accept": {contentType}, "Authorization": {"Bearer " + source.Key}}
	for page := 0; page < maxPages; page++ {
		body, response, err := providerRequest(ctx, m.client, http.MethodGet, target, headers, size)
		if err != nil {
			return err
		}
		if err := collect(body); err != nil {
			return err
		}
		target, err = nextPage(target, response.Get("Link"))
		if err != nil {
			return err
		}
		if target == "" {
			return nil
		}
	}
	return errTooLarge
}
