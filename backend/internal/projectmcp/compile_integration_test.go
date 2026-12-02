package projectmcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitaccess"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const fixturePDF = "%PDF-1.7\nlocal MCP output"
const fixtureLog = "Local MCP compile completed."

type mcpCompilerFixture struct{}

func (mcpCompilerFixture) Compile(_ context.Context, input compilejobs.Input) (compilejobs.Result, error) {
	if input.Snapshot.RootDocumentPath != "main.tex" || input.Execution.Image == "" {
		return compilejobs.Result{Status: compilejobs.StatusFailure}, nil
	}
	return compilejobs.Result{Status: compilejobs.StatusSuccess, Files: map[string][]byte{
		"output.log": []byte(fixtureLog), "output.pdf": []byte(fixturePDF),
	}}, nil
}

func (mcpCompilerFixture) WordCount(_ context.Context, snapshot projects.Snapshot) (compilejobs.WordCount, error) {
	return compilejobs.WordCount{TextWords: 6, Elements: len(snapshot.Files)}, nil
}

type mcpBearerTransport struct{ token string }

func (b mcpBearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(request)
}

func TestMCPCompileUsesRiverAndDownloads(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_MCP_COMPILE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_MCP_COMPILE_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	createUser := func() (string, string) {
		t.Helper()
		var raw [12]byte
		rand.Read(raw[:])
		id := hex.EncodeToString(raw[:])
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,'mcp-compile-test',$1)`, id); err != nil {
			t.Fatal(err)
		}
		token := "olp_" + id + "compileprobe"
		digest := sha256.Sum256([]byte(token))
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.git_access_tokens(id,user_id,token_hash,token_partial)
			VALUES ($1,$1,$2,$3)`, id, digest[:], token[:8]); err != nil {
			t.Fatal(err)
		}
		return id, token
	}
	owner, ownerToken := createUser()
	member, memberToken := createUser()
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2)`, owner, member)
	}()
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner, "MCP compile fixture", "blank")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members(project_id,user_id,role)
		VALUES ($1,$2,'readAndWrite')`, project.ID, member); err != nil {
		t.Fatal(err)
	}
	compiles, err := compilejobs.New(db, projectService)
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- compiles.RunWorker(workerCtx, mcpCompilerFixture{}, 1) }()
	defer func() {
		stopWorker()
		if err := <-workerDone; err != nil {
			t.Errorf("worker shutdown: %v", err)
		}
	}()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	service := New(db, gitaccess.New(db, true), Config{PublicURL: server.URL, DownloadKey: bytes.Repeat([]byte{5}, 32), Projects: projectService, Compile: compiles})
	service.Register(mux)
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "compile-test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   server.URL + "/project/" + project.ID + "/mcp",
			HTTPClient: &http.Client{Transport: mcpBearerTransport{token: token}}, DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	writer := connect(memberToken)
	defer writer.Close()
	call := func(name string, args map[string]any) string {
		t.Helper()
		output, err := writer.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || output.IsError || len(output.Content) != 1 {
			t.Fatalf("%s failed: %+v (%v)", name, output, err)
		}
		return output.Content[0].(*mcp.TextContent).Text
	}
	var build compilejobs.ProjectBuild
	if err := json.Unmarshal([]byte(call("compile", nil)), &build); err != nil || build.Status != compilejobs.StatusSuccess ||
		!reflect.DeepEqual(build.OutputFiles, []string{"output.log", "output.pdf"}) {
		t.Fatalf("unexpected compile response: %+v (%v)", build, err)
	}
	args := map[string]any{"buildId": build.BuildID}
	if log := call("get_compile_log", args); log != fixtureLog {
		t.Fatal("compile log differs from the saved artifact")
	}
	var count compilejobs.WordCount
	if err := json.Unmarshal([]byte(call("word_count", map[string]any{"file": "main.tex"})), &count); err != nil || count.TextWords != 6 {
		t.Fatalf("unexpected count response: %+v (%v)", count, err)
	}
	other := connect(ownerToken)
	defer other.Close()
	for _, name := range []string{"get_compile_log", "get_output_file_link"} {
		output, err := other.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !output.IsError {
			t.Fatalf("another project member could access a per-user build through %s (%v)", name, err)
		}
	}
	link := call("get_output_file_link", args)
	get := func(link string) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	output := get(link)
	data, err := io.ReadAll(output.Body)
	if err != nil || output.StatusCode != http.StatusOK || string(data) != fixturePDF ||
		!strings.HasPrefix(output.Header.Get("Content-Disposition"), "attachment") || output.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("signed artifact download: HTTP %d, content %q, error %v", output.StatusCode, data, err)
	}
	if wrong := get(strings.Replace(link, project.ID, strings.Repeat("a", 24), 1)); wrong.StatusCode != http.StatusNotFound {
		t.Fatal("a signed link worked on a different project")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, project.ID, member); err != nil {
		t.Fatal(err)
	}
	if revoked := get(link); revoked.StatusCode != http.StatusNotFound {
		t.Fatal("signed link remained valid after the member lost project access")
	}
}
