package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const maxImageBytes = 20_000_000

var (
	ErrImageStoreUnavailable = errors.New("private image storage is unavailable")
	errImageRejected         = errors.New("image service cannot accept this image format or size")
	imageObjectID            = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// ImageStore talks to the Syntrofic internal image service. Credentials and
// tokens stay server-side. Only authenticated private object reads are used.
type ImageStore struct {
	baseURL, name, password string
	client                  *http.Client

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

func NewImageStore(baseURL, name, password string) (*ImageStore, error) {
	base, err := url.Parse(baseURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || name == "" || password == "" {
		return nil, errors.New("invalid internal image service configuration")
	}
	return &ImageStore{
		baseURL: strings.TrimRight(base.String(), "/"), name: name, password: password,
		client: &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *ImageStore) authorization(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.expiresAt.After(time.Now().Add(5*time.Second)) {
		return s.token, nil
	}
	data, err := json.Marshal(struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}{s.name, s.password})
	if err != nil {
		return "", ErrImageStoreUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/tokens", bytes.NewReader(data))
	if err != nil {
		return "", ErrImageStoreUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return "", ErrImageStoreUnavailable
	}
	defer res.Body.Close()
	var dataResponse struct {
		Token     string    `json:"access_token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if res.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&dataResponse) != nil ||
		dataResponse.Token == "" || !dataResponse.ExpiresAt.After(time.Now()) {
		return "", ErrImageStoreUnavailable
	}
	s.token, s.expiresAt = dataResponse.Token, dataResponse.ExpiresAt
	return s.token, nil
}

func (s *ImageStore) request(ctx context.Context, method, path string, data []byte, contentType, key string) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := s.authorization(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, bytes.NewReader(data))
		if err != nil {
			return nil, ErrImageStoreUnavailable
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		res, err := s.client.Do(req)
		if err != nil {
			return nil, ErrImageStoreUnavailable
		}
		if res.StatusCode != http.StatusUnauthorized {
			return res, nil
		}
		res.Body.Close()
		s.mu.Lock()
		if s.token == token {
			s.token = ""
		}
		s.mu.Unlock()
	}
	return nil, ErrImageStoreUnavailable
}

func (s *ImageStore) save(ctx context.Context, key, filename string, data []byte) (string, error) {
	if len(data) > maxImageBytes {
		return "", errImageRejected
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("options", `{"visibility":"private"}`); err != nil {
		return "", err
	}
	writer, err := form.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := writer.Write(data); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	res, err := s.request(ctx, http.MethodPost, "/v1/objects", body.Bytes(), form.FormDataContentType(), key)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusCreated:
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return "", errImageRejected
	default:
		return "", ErrImageStoreUnavailable
	}
	var object struct {
		ID         string  `json:"object_id"`
		Visibility string  `json:"visibility"`
		PublicURL  *string `json:"public_url"`
		Bytes      int     `json:"bytes"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&object); err != nil || !imageObjectID.MatchString(object.ID) {
		return "", ErrImageStoreUnavailable
	}
	if object.Visibility != "private" || object.PublicURL != nil || object.Bytes != len(data) {
		return object.ID, ErrImageStoreUnavailable
	}
	return object.ID, nil
}

// ReadPrivate returns original image bytes through the authenticated internal endpoint.
func (s *ImageStore) ReadPrivate(ctx context.Context, objectID string) ([]byte, error) {
	if !imageObjectID.MatchString(objectID) {
		return nil, ErrImageStoreUnavailable
	}
	res, err := s.request(ctx, http.MethodGet, fmt.Sprintf("/v1/objects/%s/content", objectID), nil, "", "")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, ErrImageStoreUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxImageBytes+1))
	if err != nil || len(data) > maxImageBytes {
		return nil, ErrImageStoreUnavailable
	}
	return data, nil
}

func (s *ImageStore) remove(ctx context.Context, objectID string) error {
	res, err := s.request(ctx, http.MethodDelete, "/v1/objects/"+objectID, nil, "", "")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusNotFound {
		return ErrImageStoreUnavailable
	}
	return nil
}
