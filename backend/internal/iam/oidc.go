package iam

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"golang.org/x/oauth2"
)

const DefaultCallbackPath = "/auth/callback"

type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
}

type Service struct {
	db                 *sql.DB
	oauth              oauth2.Config
	verifier           *oidc.IDTokenVerifier
	client             *http.Client
	callbackPath       string
	endSessionURL      string
	secure             bool
	adminIDs           map[string]bool
	templateManagerIDs map[string]bool
	revokers           []CredentialRevoker
}

var callbackPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9_-]+)+$`)

func New(ctx context.Context, db *sql.DB, cfg Config) (*Service, error) {
	if db == nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("OIDC requires a database, client ID and client secret")
	}
	issuer, ok := parseProviderURL(cfg.Issuer, true)
	if !ok || issuer.RawQuery != "" || issuer.ForceQuery {
		return nil, errors.New("invalid OIDC issuer URL")
	}
	redirect, ok := parseProviderURL(cfg.RedirectURL, true)
	if !ok || redirect.RawQuery != "" || redirect.ForceQuery || redirect.RawPath != "" ||
		!callbackPathPattern.MatchString(redirect.Path) || redirect.Path == "/login" || redirect.Path == "/logout" {
		return nil, errors.New("invalid OIDC callback URL")
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	client = httpapp.ConnTrackerFromContext(ctx).HTTPClient(httpapp.ClientCasdoor, client)
	providerCtx := oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(providerCtx, cfg.Issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	var discovery struct {
		JWKSURI            string `json:"jwks_uri"`
		EndSessionEndpoint string `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, errors.New("invalid OIDC discovery response")
	}
	endpoint := provider.Endpoint()
	for _, raw := range []string{endpoint.AuthURL, endpoint.TokenURL, discovery.JWKSURI} {
		if _, ok := parseProviderURL(raw, issuer.Scheme == "http"); !ok {
			return nil, errors.New("invalid endpoint in OIDC discovery response")
		}
	}
	var endSessionURL string
	if discovery.EndSessionEndpoint != "" {
		if _, ok := parseProviderURL(discovery.EndSessionEndpoint, issuer.Scheme == "http"); ok {
			endSessionURL = discovery.EndSessionEndpoint
		}
	}
	return &Service{
		db: db,
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
			Endpoint: endpoint, RedirectURL: cfg.RedirectURL,
			Scopes: []string{oidc.ScopeOpenID, "profile", "email"},
		},
		verifier:      provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		client:        client,
		callbackPath:  redirect.Path,
		endSessionURL: endSessionURL,
		secure:        redirect.Scheme == "https",
	}, nil
}

// CallbackPath identifies the existing OIDC response route during maintenance.
func (s *Service) CallbackPath() string { return s.callbackPath }

func parseProviderURL(raw string, allowLoopback bool) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, false
	}
	if u.Scheme == "https" {
		return u, true
	}
	host := u.Hostname()
	if u.Scheme == "http" && allowLoopback && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()) {
		return u, true
	}
	return nil, false
}

type identity struct {
	Issuer  string
	Subject string
	User
}

func (s *Service) exchange(ctx context.Context, code string, flow loginFlow) (identity, error) {
	ctx = oidc.ClientContext(ctx, s.client)
	token, err := s.oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return identity{}, errors.New("OIDC code exchange failed")
	}
	raw, _ := token.Extra("id_token").(string)
	verified, err := s.verifier.Verify(ctx, raw)
	if err != nil || verified.Subject == "" || len(verified.Subject) > 255 ||
		subtle.ConstantTimeCompare([]byte(verified.Nonce), []byte(flow.Nonce)) != 1 {
		return identity{}, errors.New("invalid OIDC identity token")
	}
	if verified.AccessTokenHash != "" && verified.VerifyAccessToken(token.AccessToken) != nil {
		return identity{}, errors.New("invalid OIDC access token hash")
	}
	var claims struct {
		AuthorizedParty string `json:"azp"`
		Email           string `json:"email"`
		EmailVerified   bool   `json:"email_verified"`
		FirstName       string `json:"given_name"`
		LastName        string `json:"family_name"`
		DisplayName     string `json:"name"`
		Username        string `json:"preferred_username"`
	}
	if err := verified.Claims(&claims); err != nil {
		return identity{}, errors.New("invalid OIDC identity claims")
	}
	if (claims.AuthorizedParty != "" || len(verified.Audience) > 1) && claims.AuthorizedParty != s.oauth.ClientID {
		return identity{}, errors.New("invalid OIDC authorized party")
	}
	if strings.ContainsRune(verified.Issuer, 0) || strings.ContainsRune(verified.Subject, 0) {
		return identity{}, errors.New("invalid OIDC identity subject")
	}
	return identity{
		Issuer: verified.Issuer, Subject: verified.Subject,
		User: User{
			Email: cleanClaim(claims.Email, 320), EmailVerified: claims.EmailVerified,
			FirstName: cleanClaim(claims.FirstName, 255), LastName: cleanClaim(claims.LastName, 255),
			DisplayName: cleanClaim(claims.DisplayName, 255), Username: cleanClaim(claims.Username, 255),
		},
	}, nil
}

func cleanClaim(value string, maxRunes int) string {
	value = strings.ReplaceAll(value, "\x00", "")
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "")
	}
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return value
}
