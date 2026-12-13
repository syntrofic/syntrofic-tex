package gitbridge

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

const (
	maxRequest        = 256 << 20
	gitRequestTimeout = 2 * time.Minute
)

type repoLock struct {
	mu   sync.Mutex
	refs int
}

// Service authenticates and serves private repositories. The object directory
// must persist with the application database: the latter stores the tip hash.
type Service struct {
	root    string
	auth    Authenticate
	backend Backend
	locksMu sync.Mutex
	locks   map[string]*repoLock
}

func New(root string, auth Authenticate, backend Backend) (*Service, error) {
	if root == "" || auth == nil || backend == nil {
		return nil, errors.New("Git bridge requires an object directory, token authentication and a project backend")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve Git object directory: %w", err)
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return nil, fmt.Errorf("create Git object directory: %w", err)
	}
	if entries, err := os.ReadDir(absolute); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), ".incoming-") {
				_ = os.RemoveAll(filepath.Join(absolute, entry.Name()))
			}
		}
	}
	return &Service{root: absolute, auth: auth, backend: backend, locks: make(map[string]*repoLock)}, nil
}

func (s *Service) lockProject(projectID string) func() {
	s.locksMu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*repoLock)
	}
	entry := s.locks[projectID]
	if entry == nil {
		entry = &repoLock{}
		s.locks[projectID] = entry
	}
	entry.refs++
	s.locksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.locksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(s.locks, projectID)
		}
		s.locksMu.Unlock()
	}
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.Handle("GET /git/{repository}/info/refs", s)
	mux.Handle("POST /git/{repository}/git-upload-pack", s)
	mux.Handle("POST /git/{repository}/git-receive-pack", s)
	mux.HandleFunc("POST /git/{repository}/info/lfs/objects/batch", func(w http.ResponseWriter, r *http.Request) {
		if !kernel.ValidObjectID(strings.TrimSuffix(r.PathValue("repository"), ".git")) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprintln(w, `{"message":"ERROR: Git LFS is unavailable on Syntrofic TeX"}`)
	})
}

type gitRequest struct {
	projectID, service string
	advertise          bool
}

func parseRequest(r *http.Request) (gitRequest, bool) {
	if !strings.HasPrefix(r.URL.Path, "/git/") {
		return gitRequest{}, false
	}
	id, tail, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/git/"), "/")
	id = strings.TrimSuffix(id, ".git")
	if !ok || !kernel.ValidObjectID(id) {
		return gitRequest{}, false
	}
	req := gitRequest{projectID: id}
	switch {
	case r.Method == http.MethodGet && tail == "info/refs":
		query := r.URL.Query()["service"]
		if len(query) != 1 {
			return gitRequest{}, false
		}
		req.service, req.advertise = query[0], true
	case r.Method == http.MethodPost:
		req.service = tail
	default:
		return gitRequest{}, false
	}
	return req, req.service == transport.UploadPackService || req.service == transport.ReceivePackService
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req, ok := parseRequest(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	username, token, basic := r.BasicAuth()
	if !basic || username != "git" || token == "" || len(token) > 512 {
		challenge(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gitRequestTimeout)
	defer cancel()
	user, err := s.auth(ctx, token)
	if errors.Is(err, ErrForbidden) || err == nil && user == "" {
		challenge(w)
		return
	}
	if err != nil {
		http.Error(w, "Git authentication unavailable", http.StatusServiceUnavailable)
		return
	}

	var body io.ReadCloser
	if !req.advertise {
		if r.Header.Get("Content-Type") != "application/x-"+req.service+"-request" {
			http.Error(w, "invalid Git request content type", http.StatusUnsupportedMediaType)
			return
		}
		if r.ContentLength > maxRequest {
			http.Error(w, "Git request too large", http.StatusRequestEntityTooLarge)
			return
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(gitRequestTimeout))
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		defer r.Body.Close()
		body = r.Body
		switch r.Header.Get("Content-Encoding") {
		case "", "identity":
		case "gzip":
			reader, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "invalid Git request compression", http.StatusBadRequest)
				return
			}
			defer reader.Close()
			body = http.MaxBytesReader(w, reader, maxRequest)
		default:
			http.Error(w, "unsupported Git request compression", http.StatusUnsupportedMediaType)
			return
		}
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(gitRequestTimeout))
	unlock := s.lockProject(req.projectID)
	defer unlock()
	if ctx.Err() != nil {
		return
	}

	write := req.service == transport.ReceivePackService
	repo, err := s.open(ctx, req.projectID, user, write)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	defer repo.objects.Close()

	suffix := "result"
	if req.advertise {
		suffix = "advertisement"
	}
	w.Header().Set("Content-Type", "application/x-"+req.service+"-"+suffix)
	out := &protocolWriter{ResponseWriter: w}
	gitProtocol := r.Header.Get("Git-Protocol")
	if write {
		err = s.receive(ctx, req, repo, user, gitProtocol, body, out)
	} else {
		store := repo.storer
		if !req.advertise {
			store.EncodedObjectStorer = &publishedObjects{EncodedObjectStorer: repo.objects, head: plumbing.NewHash(repo.state.Head)}
		}
		err = transport.UploadPack(ctx, store, body, out, &transport.UploadPackRequest{
			GitProtocol: gitProtocol, AdvertiseRefs: req.advertise, StatelessRPC: true,
		})
	}
	if err != nil && !out.started {
		writeBackendError(w, err)
	}
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Git Bridge"`)
	http.Error(w, "Log in with the username 'git' and use your Git authentication token as the password.", http.StatusUnauthorized)
}

func writeBackendError(w http.ResponseWriter, err error) {
	w.Header().Del("Content-Type")
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "Project not found", http.StatusNotFound)
	case errors.Is(err, ErrForbidden):
		http.Error(w, "Forbidden", http.StatusForbidden)
	case errors.Is(err, ErrConflict):
		http.Error(w, ErrConflict.Error(), http.StatusConflict)
	case errors.Is(err, ErrInvalid):
		http.Error(w, ErrInvalid.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "Git service unavailable", http.StatusServiceUnavailable)
	}
}

type protocolWriter struct {
	http.ResponseWriter
	started bool
}

func (w *protocolWriter) Write(data []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(data)
}
func (w *protocolWriter) Close() error { return nil }

func logFailedRepository(project string, err error) {
	slog.Warn("Git repository operation failed", "project", project, "error", err)
}
