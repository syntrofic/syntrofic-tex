package projectmcp

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	downloadAudience = "mcp-download"
	downloadLinkTTL  = 5 * time.Minute
)

type compileBuildInput struct {
	BuildID      string `json:"buildId" jsonschema:"Build identifier returned by compile."`
	CLSIServerID string `json:"clsiServerId,omitempty" jsonschema:"Optional upstream compiler server identifier."`
}

type outputLinkInput struct {
	BuildID      string `json:"buildId" jsonschema:"Build identifier returned by compile."`
	CLSIServerID string `json:"clsiServerId,omitempty" jsonschema:"Optional upstream compiler server identifier."`
	File         string `json:"file,omitempty" jsonschema:"Output file as listed by compile, default output.pdf."`
}

type wordCountInput struct {
	File         string `json:"file,omitempty" jsonschema:"Project-relative TeX file, default main document."`
	CLSIServerID string `json:"clsiServerId,omitempty" jsonschema:"Optional upstream compiler server identifier."`
}

func (s *Service) addCompileTools(server *mcp.Server) {
	addTool(server, "compile", "Compile the saved project and return its status, build identifier and output files.",
		func(ctx context.Context, _ emptyInput) (any, error) {
			actor := requestActor(ctx)
			result, err := s.compile.CompileProject(ctx, actor.UserID, actor.ProjectID)
			if err != nil || result.Status != "too-recently-compiled" {
				return result, err
			}
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timer.C:
				return s.compile.CompileProject(ctx, actor.UserID, actor.ProjectID)
			}
		})
	addTool(server, "get_compile_log", "Read the output.log of a compile.",
		func(ctx context.Context, input compileBuildInput) (any, error) {
			actor := requestActor(ctx)
			if !validCompileBuildID(input.BuildID) {
				return nil, errors.New("invalid build identifier")
			}
			data, err := s.compile.ProjectBuildArtifact(ctx, actor.UserID, actor.ProjectID, input.BuildID, "output.log")
			if err != nil {
				return nil, err
			}
			return strings.ToValidUTF8(string(data), "\uFFFD"), nil
		})
	addTool(server, "get_output_file_link", "Get a download link for a compile artifact, with a five-minute expiry. The default is output.pdf.",
		func(ctx context.Context, input outputLinkInput) (any, error) {
			actor := requestActor(ctx)
			if len(s.downloadKey) == 0 {
				return nil, errors.New("compile download links are unavailable")
			}
			if !validCompileBuildID(input.BuildID) {
				return nil, errors.New("invalid build identifier")
			}
			file := input.File
			if file == "" {
				file = "output.pdf"
			}
			if err := s.compile.HasProjectBuildArtifact(ctx, actor.UserID, actor.ProjectID, input.BuildID, file); err != nil {
				return nil, err
			}
			claims := &downloadClaims{ProjectID: actor.ProjectID, UserID: actor.UserID, BuildID: input.BuildID, File: file}
			token, err := signCompileDownload(s.downloadKey, claims, time.Now())
			if err != nil {
				return nil, err
			}
			return actor.Origin + "/project/" + actor.ProjectID + "/mcp/download/" + token, nil
		})
	addTool(server, "word_count", "Count words in the main document or a saved TeX file with TeXcount.",
		func(ctx context.Context, input wordCountInput) (any, error) {
			actor := requestActor(ctx)
			return s.compile.ProjectWordCount(ctx, actor.UserID, actor.ProjectID, strings.TrimPrefix(input.File, "/"))
		})
}

// ParseDownloadKey decodes the optional, installation-specific download key.
func ParseDownloadKey(value string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	key, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, errors.New("MCP download key must be 32 bytes encoded as unpadded base64url")
	}
	return key, nil
}

type downloadClaims struct {
	jwt.Claims
	ProjectID string `json:"projectId"`
	UserID    string `json:"userId"`
	BuildID   string `json:"buildId"`
	File      string `json:"file"`
}

func signCompileDownload(key []byte, claims *downloadClaims, now time.Time) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return "", err
	}
	claims.Audience = jwt.Audience{downloadAudience}
	claims.IssuedAt = jwt.NewNumericDate(now)
	claims.Expiry = jwt.NewNumericDate(now.Add(downloadLinkTTL))
	return jwt.Signed(signer).Claims(claims).Serialize()
}

func compileDownloadClaims(key []byte, token, projectID string, now time.Time) (downloadClaims, bool) {
	var claims downloadClaims
	if len(key) != 32 || token == "" || len(token) > 4096 {
		return claims, false
	}
	signed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil || signed.Claims(key, &claims) != nil {
		return claims, false
	}
	valid := claims.ProjectID == projectID && validCompileBuildID(claims.UserID) &&
		validCompileBuildID(claims.BuildID) && claims.File != "" && claims.Expiry != nil && claims.IssuedAt != nil &&
		now.Before(claims.Expiry.Time()) && claims.Expiry.Time().Sub(claims.IssuedAt.Time()) <= downloadLinkTTL &&
		claims.ValidateWithLeeway(jwt.Expected{AnyAudience: jwt.Audience{downloadAudience}, Time: now}, 0) == nil
	return claims, valid
}

func validCompileBuildID(id string) bool {
	if len(id) != 24 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *Service) downloadOutputFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if s.editorOpen != nil {
		open, err := s.editorOpen(r.Context())
		if err != nil || !open {
			http.Error(w, "Syntrofic TeX is currently down for maintenance.", http.StatusServiceUnavailable)
			return
		}
	}
	claims, ok := compileDownloadClaims(s.downloadKey, r.PathValue("token"), r.PathValue("projectID"), time.Now())
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, _, err := s.projects.ProjectRole(r.Context(), claims.UserID, claims.ProjectID); err != nil {
		http.NotFound(w, r)
		return
	}
	if s.db != nil {
		err := consumeToolRate(r.Context(), actor{ProjectID: claims.ProjectID, UserID: claims.UserID, service: s}, "download_output_file")
		if errors.Is(err, errRateLimited) {
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	s.compile.DownloadProjectBuildArtifact(w, r, claims.UserID, claims.ProjectID, claims.BuildID, claims.File)
}
