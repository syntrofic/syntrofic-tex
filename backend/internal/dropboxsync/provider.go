package dropboxsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
)

const maxFile = 50 << 20

type provider struct {
	client                        *http.Client
	key, secret, redirect         string
	authorizeURL, api, contentAPI string
}

func newProvider(client *http.Client, key, secret, redirect string) *provider {
	return &provider{
		client: client, key: key, secret: secret, redirect: redirect,
		authorizeURL: "https://www.dropbox.com/oauth2/authorize",
		api:          "https://api.dropboxapi.com", contentAPI: "https://content.dropboxapi.com",
	}
}

func (p *provider) authorize(state, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {p.key}, "redirect_uri": {p.redirect}, "response_type": {"code"}, "token_access_type": {"offline"},
		"state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"scope": {"files.metadata.read files.metadata.write files.content.read files.content.write"},
	}
	return p.authorizeURL + "?" + query.Encode()
}

type credentials struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	AccountID string `json:"account_id"`
}

func (p *provider) token(ctx context.Context, form url.Values) (credentials, error) {
	form.Set("client_id", p.key)
	form.Set("client_secret", p.secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return credentials{}, errRemote
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token credentials
	err = p.response(req, 64<<10, &token)
	if isAuthRevoked(err) {
		return credentials{}, errAuthRevoked
	}
	if err != nil || token.Access == "" || len(token.Access) > 4096 || len(token.Refresh) > 4096 {
		return credentials{}, errRemote
	}
	return token, nil
}

func (p *provider) exchange(ctx context.Context, code, verifier string) (credentials, error) {
	if code == "" || len(code) > 4096 {
		return credentials{}, errRemote
	}
	c, err := p.token(ctx, url.Values{
		"code": {code}, "grant_type": {"authorization_code"}, "redirect_uri": {p.redirect}, "code_verifier": {verifier},
	})
	if err != nil || c.Refresh == "" || c.AccountID == "" || len(c.AccountID) > 250 {
		return credentials{}, errRemote
	}
	return c, nil
}

func (p *provider) refresh(ctx context.Context, token string) (credentials, error) {
	return p.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}})
}

func (p *provider) revoke(ctx context.Context, token string) error {
	return p.rpc(ctx, token, "/2/auth/token/revoke", nil, nil)
}

type remoteError struct {
	status int
	tag    string
}

func (e *remoteError) Error() string { return fmt.Sprintf("Dropbox API response %d", e.status) }

func pathError(err error, kind string) bool {
	var result *remoteError
	return errors.As(err, &result) && result.status == http.StatusConflict && strings.Contains(result.tag, kind)
}

func isAuthRevoked(err error) bool {
	if errors.Is(err, errAuthRevoked) {
		return true
	}
	var result *remoteError
	if !errors.As(err, &result) {
		return false
	}
	if result.status == http.StatusUnauthorized {
		return true
	}
	if result.status == http.StatusBadRequest && strings.Contains(result.tag, "invalid_grant") {
		return true
	}
	return strings.Contains(result.tag, "invalid_access_token") || strings.Contains(result.tag, "expired_access_token")
}

func (p *provider) response(req *http.Request, limit int64, destination any) error {
	reply, err := p.client.Do(req)
	if err != nil {
		return errRemote
	}
	defer reply.Body.Close()
	if reply.StatusCode < 200 || reply.StatusCode >= 300 {
		var failure struct {
			Summary string `json:"error_summary"`
			Error   string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(reply.Body, 32<<10)).Decode(&failure)
		tag := failure.Summary
		if tag == "" {
			tag = failure.Error
		}
		return &remoteError{status: reply.StatusCode, tag: tag}
	}
	if destination == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(reply.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return errLimit
	}
	if content, ok := destination.(*[]byte); ok {
		*content = data
		return nil
	}
	if json.Unmarshal(data, destination) != nil {
		return errRemote
	}
	return nil
}

func (p *provider) rpc(ctx context.Context, token, endpoint string, payload, output any) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api+endpoint, body)
	if err != nil {
		return errRemote
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return p.response(req, 8<<20, output)
}

type remoteEntry struct {
	Kind        string `json:".tag"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayPath string `json:"path_display"`
	Hash        string `json:"content_hash"`
	Revision    string `json:"rev"`
	Size        int64  `json:"size"`
}

func (p *provider) list(ctx context.Context, token, path string, recursive bool) ([]remoteEntry, error) {
	endpoint := "/2/files/list_folder"
	var args any = map[string]any{"path": path, "recursive": recursive, "include_deleted": false}
	var items []remoteEntry
	for page := 0; page < 256; page++ {
		var reply struct {
			Entries []remoteEntry `json:"entries"`
			Cursor  string        `json:"cursor"`
			More    bool          `json:"has_more"`
		}
		if err := p.rpc(ctx, token, endpoint, args, &reply); err != nil {
			return nil, err
		}
		if len(reply.Entries) > 10000-len(items) {
			return nil, errLimit
		}
		items = append(items, reply.Entries...)
		if !reply.More {
			return items, nil
		}
		if reply.Cursor == "" {
			return nil, errRemote
		}
		endpoint, args = "/2/files/list_folder/continue", map[string]string{"cursor": reply.Cursor}
	}
	return nil, errLimit
}

func (p *provider) createFolder(ctx context.Context, token, path string, autorename bool) (remoteEntry, error) {
	var result struct {
		Metadata remoteEntry `json:"metadata"`
	}
	err := p.rpc(ctx, token, "/2/files/create_folder_v2", map[string]any{"path": path, "autorename": autorename}, &result)
	return result.Metadata, err
}

func (p *provider) remove(ctx context.Context, token, path, revision string) error {
	err := p.rpc(ctx, token, "/2/files/delete_v2", map[string]string{"path": path, "parent_rev": revision}, nil)
	if pathError(err, "not_found") {
		return nil
	}
	return err
}

func (p *provider) download(ctx context.Context, token, path string) ([]byte, error) {
	var output []byte
	err := p.content(ctx, token, "/2/files/download", map[string]string{"path": path}, nil, &output)
	return output, err
}

func (p *provider) upload(ctx context.Context, token, path, previousRevision string, data []byte) (remoteEntry, error) {
	var file remoteEntry
	var mode any = "add"
	if previousRevision != "" {
		mode = map[string]string{".tag": "update", "update": previousRevision}
	}
	args := map[string]any{"path": path, "mode": mode, "autorename": false, "strict_conflict": true, "mute": true}
	err := p.content(ctx, token, "/2/files/upload", args, data, &file)
	return file, err
}

func (p *provider) content(ctx context.Context, token, endpoint string, args any, data []byte, destination any) error {
	if len(data) > maxFile {
		return errLimit
	}
	header, err := json.Marshal(args)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.contentAPI+endpoint, bytes.NewReader(data))
	if err != nil {
		return errRemote
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Dropbox-API-Arg", asciiJSON(string(header)))
	if endpoint == "/2/files/upload" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return p.response(req, maxFile, destination)
}

// The Dropbox-API-Arg header requires ASCII JSON, even for Unicode filenames.
func asciiJSON(raw string) string {
	var output strings.Builder
	for _, character := range raw {
		if character < 127 {
			output.WriteRune(character)
			continue
		}
		for _, encoded := range utf16.Encode([]rune{character}) {
			code := strconv.FormatUint(uint64(encoded), 16)
			output.WriteString("\\u" + strings.Repeat("0", 4-len(code)) + code)
		}
	}
	return output.String()
}
