package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func verifyProductConversions(t *testing.T, db *sql.DB, handler http.Handler, owner, session, csrf, otherProject string) {
	t.Helper()
	const text = "Sandboxed Pandoc 中文正文"
	request := func(method, target string, body io.Reader, contentType string, signed bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, body).WithContext(t.Context())
		if signed {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: session})
			req.Header.Set("X-Csrf-Token", csrf)
		}
		req.Header.Set("Content-Type", contentType)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		return reply
	}
	status := func(reply *httptest.ResponseRecorder, want int) {
		t.Helper()
		if reply.Code != want {
			t.Fatalf("document conversion status %d, expected %d: %s", reply.Code, want, reply.Body)
		}
	}
	upload := func(target, name string, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("name", name); err != nil {
			t.Fatal(err)
		}
		file, err := form.CreateFormFile("qqfile", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return request(http.MethodPost, target, &body, form.FormDataContentType(), true)
	}
	imported := func(result *httptest.ResponseRecorder) string {
		t.Helper()
		status(result, http.StatusOK)
		var payload struct {
			Success   bool   `json:"success"`
			ProjectID string `json:"project_id"`
		}
		if err := json.Unmarshal(result.Body.Bytes(), &payload); err != nil || !payload.Success || payload.ProjectID == "" {
			t.Fatalf("invalid import response: %s", result.Body)
		}
		project, err := projects.New(db).Snapshot(t.Context(), owner, payload.ProjectID)
		if err != nil || project.Compiler != "lualatex" || project.RootDocumentPath != "main.tex" ||
			len(project.Files) != 1 || !bytes.Contains(project.Files[0].Content, []byte(text)) {
			t.Fatalf("import did not produce a LuaLaTeX project with the supplied text: %v", err)
		}
		return payload.ProjectID
	}
	result := upload("/project/new/import-document?type=markdown", "Conversion API fixture.md",
		[]byte("# Conversion\n\n"+text+" with $x^2$.\n"))
	projectID := imported(result)
	invalid := upload("/project/new/import-docx", "invalid.docx", []byte("not a Word file"))
	status(invalid, http.StatusUnprocessableEntity)
	var problem struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(invalid.Body.Bytes(), &problem); err != nil || problem.Error == "" {
		t.Fatal("invalid DOCX did not return a diagnostic")
	}
	for kind, entry := range map[string]string{
		"docx": "word/document.xml", "markdown": "main.md", "html": "main.html",
	} {
		target := "/project/" + projectID + "/download/conversion/" + kind + "?responseFormat=json&rootResourcePath=%2Fmain.tex"
		reply := request(http.MethodGet, target, nil, "", true)
		status(reply, http.StatusOK)
		var prepared struct {
			DownloadURL string `json:"downloadUrl"`
		}
		if err := json.Unmarshal(reply.Body.Bytes(), &prepared); err != nil || !strings.HasPrefix(prepared.DownloadURL, "/project/"+projectID+"/") {
			t.Fatalf("invalid conversion download URL: %s", reply.Body)
		}
		status(request(http.MethodGet, prepared.DownloadURL, nil, "", false), http.StatusUnauthorized)
		status(request(http.MethodGet, strings.Replace(prepared.DownloadURL, projectID, otherProject, 1), nil, "", true), http.StatusNotFound)
		artifact := request(http.MethodGet, prepared.DownloadURL, nil, "", true)
		status(artifact, http.StatusOK)
		if !strings.HasPrefix(artifact.Header().Get("Content-Disposition"), "attachment;") {
			t.Fatalf("%s artifact was not served as an attachment", kind)
		}
		data := artifact.Body.Bytes()
		bundle, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		content, err := bundle.Open(entry)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := io.ReadAll(content)
		content.Close()
		if err != nil {
			t.Fatal(err)
		}
		plain := string(actual)
		if kind == "docx" {
			var words strings.Builder
			decoder := xml.NewDecoder(bytes.NewReader(actual))
			for {
				token, err := decoder.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if chars, ok := token.(xml.CharData); ok {
					words.Write(chars)
				}
			}
			plain = words.String()
		}
		if !strings.Contains(plain, text) {
			t.Fatalf("%s did not contain the expected project text: %.300s", entry, plain)
		}
		if kind == "docx" {
			imported(upload("/project/new/import-docx", "Round trip.docx", data))
		}
	}
	if _, err := db.ExecContext(t.Context(), `
		UPDATE syntrofic_tex.document_conversion_limits SET hits = 5, window_start = CURRENT_TIMESTAMP
		WHERE user_id = $1 AND scope = $2`, owner, "export:"+projectID); err != nil {
		t.Fatal(err)
	}
	status(request(http.MethodGet, "/project/"+projectID+"/download/conversion/docx", nil, "", true),
		http.StatusTooManyRequests)
}
