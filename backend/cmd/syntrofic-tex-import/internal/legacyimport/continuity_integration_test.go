package legacyimport

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestImportAccountAndSharingContinuity(t *testing.T) {
	mongoURL := os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_MONGO_URI")
	pgURL := os.Getenv("SYNTROFIC_TEX_TEST_IMPORT_CONTINUITY_URL")
	if mongoURL == "" || pgURL == "" {
		t.Skip("set disposable MongoDB and continuity PostgreSQL URLs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURL))
	must(t, err)
	mdb := client.Database("syntrofic_continuity_fixture_" + bson.NewObjectID().Hex())
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mdb.Drop(cleanup)
		_ = client.Disconnect(cleanup)
	}()
	db, err := postgres.Open(pgURL)
	must(t, err)
	defer db.Close()
	must(t, postgres.Migrate(ctx, db, slog.New(slog.NewTextHandler(io.Discard, nil))))
	files, err := os.OpenRoot(t.TempDir())
	must(t, err)
	defer files.Close()

	issuer := "https://casdoor.fixture"
	oldOwner, oldReader := bson.NewObjectID(), bson.NewObjectID()
	owner, reader, joiner, secondJoiner := bson.NewObjectID().Hex(), bson.NewObjectID().Hex(), bson.NewObjectID().Hex(), bson.NewObjectID().Hex()
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject)
		VALUES ($1,$5,$1),($2,$5,$2),($3,$5,$3),($4,$5,$4)`, owner, reader, joiner, secondJoiner, issuer)
	must(t, err)
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3,$4)`, owner, reader, joiner, secondJoiner)
	}()
	insert := func(collection string, data bson.M) {
		t.Helper()
		_, err := mdb.Collection(collection).InsertOne(ctx, data)
		must(t, err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	insert("users", bson.M{"_id": oldOwner,
		"hashedPassword": "dropped fixture field", "overleaf": bson.M{"accessToken": "dropped fixture field"},
		"features": bson.M{"compileTimeout": 239, "versioning": true, "trackChanges": true, "gitBridge": true},
		"featuresOverrides": []bson.M{
			{"note": "plan fixture", "features": bson.M{"compileTimeout": 400}},
			{"note": "admin-panel", "features": bson.M{"compileTimeout": 94, "versioning": false, "trackChanges": false}},
		},
		"ace": bson.M{"mode": "vim", "theme": "textmate", "fontSize": 18, "autoComplete": false,
			"lineHeight": "invalid", "zotero": bson.M{"token": "dropped fixture field"}},
		"completedTutorials": bson.M{
			"review-mode":             now,
			"workbench-consent":       bson.M{"state": "completed", "updatedAt": now},
			"history-restore-promo":   bson.M{"state": "postponed", "updatedAt": now},
			"new-editor-intro":        bson.M{"state": "postponed", "updatedAt": now, "postponedUntil": now.Add(-time.Hour)},
			"unknown-source-tutorial": now,
		},
	})
	insert("users", bson.M{"_id": oldReader, "ace": bson.M{"mode": "emacs", "fontSize": 22}})
	insert("spellingPreferences", bson.M{"token": oldOwner.Hex(), "learnedWords": []string{"Graphème", "Graphème"}})
	insert("spellingPreferences", bson.M{"token": oldOwner, "learnedWords": []string{"文献"}})
	insert("spellingPreferences", bson.M{"token": oldReader.Hex(), "learnedWords": []string{"old-dictionary"}})
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_preferences (user_id,settings,locale,learned_words)
		VALUES ($1,'{"mode":"vim"}','de','["new-dictionary"]')`, reader)
	must(t, err)
	emptyTag := bson.NewObjectID()
	insert("tags", bson.M{"_id": emptyTag, "user_id": oldOwner.Hex(), "name": "Empty tag", "color": "#aabbcc", "project_ids": []string{}})

	var sharingKey [32]byte
	_, err = rand.Read(sharingKey[:])
	must(t, err)
	service := projects.New(db)
	must(t, service.ConfigureSharing(base64.RawURLEncoding.EncodeToString(sharingKey[:]), projects.InvitationMailConfig{}, nil))
	mapping := map[string]string{oldOwner.Hex(): owner, oldReader.Hex(): reader}
	imp, err := New(mdb, files, db, service, "continuity", issuer, mapping)
	must(t, err)
	withoutLinks, err := New(mdb, files, db, projects.New(db), "continuity", issuer, mapping)
	must(t, err)
	normalProject := func(name, level string) bson.M {
		id, folder, doc := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
		insert("docs", bson.M{"_id": doc, "project_id": id, "lines": []string{"Fixture file"}})
		return bson.M{"_id": id, "name": name, "owner_ref": oldOwner, "rootDoc_id": doc, "publicAccesLevel": level,
			"rootFolder": []bson.M{{"_id": folder, "name": "rootFolder", "docs": []bson.M{{"_id": doc, "name": "main.tex"}}}}}
	}
	legacy := normalProject("Legacy sharing fixture", "tokenBased")
	legacyID := legacy["_id"].(bson.ObjectID).Hex()
	edit, read := "1234567890abcdefghijkl", "mnopqrstuvwx"
	legacy["tokens"] = bson.M{"readOnly": read, "readAndWrite": edit, "readAndWritePrefix": "1234567890"}
	legacy["tokenAccessReadOnly_refs"] = []bson.ObjectID{oldReader, bson.NewObjectID()}
	legacy["trashed"] = []bson.ObjectID{oldReader}
	insert("projects", legacy)
	tokenTag := bson.NewObjectID()
	insert("tags", bson.M{"_id": tokenTag, "user_id": oldReader.Hex(), "name": "Private tag",
		"project_ids": []string{legacyID}})
	modern := normalProject("Reusable sharing fixture", "private")
	modernID := modern["_id"].(bson.ObjectID).Hex()
	insert("projects", modern)
	var oldBearer [24]byte
	_, err = rand.Read(oldBearer[:])
	must(t, err)
	token := hex.EncodeToString(oldBearer[:])
	digest := hmac.New(sha256.New, []byte("overleaf-token-invite"))
	_, _ = digest.Write([]byte(token))
	insert("projectInvites", bson.M{"projectId": modern["_id"], "reusable": true, "privileges": "review",
		"tokenHmac": hex.EncodeToString(digest.Sum(nil)), "expires": nil, "encryptedToken": "unused fixture value"})
	group := normalProject("Group sharing fixture", "readAndWrite")
	groupID := group["_id"].(bson.ObjectID).Hex()
	insert("projects", group)
	insert("projectInvites", bson.M{"projectId": group["_id"], "reusable": true, "privileges": "readAndWrite",
		"tokenHmac": hex.EncodeToString(digest.Sum(nil)), "expires": nil, "subscriptionId": bson.NewObjectID()})
	insert("projectInvites", bson.M{"projectId": group["_id"], "reusable": true, "privileges": "readAndWrite",
		"tokenHmac": hex.EncodeToString(digest.Sum(nil)), "expires": now.Add(-time.Hour)})

	result, err := withoutLinks.Run(ctx, legacyID, false)
	must(t, err)
	if result.ShareLinks != 0 || len(result.SharingWarnings) != 1 {
		t.Fatal("legacy link access must require an explicit target sharing key")
	}
	for _, fixture := range []struct {
		id                       string
		links, members, warnings int
	}{{legacyID, 2, 1, 1}, {modernID, 1, 0, 0}, {groupID, 0, 0, 2}} {
		for _, apply := range []bool{false, true} {
			result, err := imp.Run(ctx, fixture.id, apply)
			must(t, err)
			want := "ready"
			if apply {
				want = "imported"
			}
			if result.Status != want || result.ShareLinks != fixture.links || result.SharedAccounts != fixture.members ||
				len(result.SharingWarnings) != fixture.warnings {
				t.Fatalf("unexpected safe link inventory: %+v", result)
			}
			encoded, err := json.Marshal(result)
			must(t, err)
			if strings.Contains(string(encoded), token) || strings.Contains(string(encoded), read) || strings.Contains(string(encoded), edit) {
				t.Fatal("project report exposes link contents")
			}
		}
	}
	for _, source := range imp.Accounts() {
		dry, err := imp.RunAccount(ctx, source, false)
		must(t, err)
		if dry.Status != "ready" || dry.Tags != 1 {
			t.Fatal("account dry run missed personal tags")
		}
		var exists bool
		must(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM syntrofic_tex.legacy_account_imports WHERE source_user_id=$1)`, source).Scan(&exists))
		if exists {
			t.Fatal("account dry run wrote provenance")
		}
		apply, err := imp.RunAccount(ctx, source, true)
		must(t, err)
		if apply.Status != "imported" {
			t.Fatal("account settings were not imported")
		}
	}
	ownerFeatures, err := accountfeatures.ForUser(ctx, db, owner, 180)
	must(t, err)
	if ownerFeatures.CompileTimeout != 94 || ownerFeatures.Versioning || ownerFeatures.TrackChanges {
		t.Fatalf("saved admin settings did not take final precedence: %+v", ownerFeatures)
	}
	_, err = db.ExecContext(ctx, `UPDATE syntrofic_tex.legacy_account_imports SET features_imported=false WHERE user_id=$1`, reader)
	must(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO syntrofic_tex.account_feature_overrides(user_id,compile_timeout) VALUES($1,217)`, reader)
	must(t, err)
	_, err = mdb.Collection("users").UpdateOne(ctx, bson.M{"_id": oldReader}, bson.M{"$set": bson.M{
		"features":     bson.M{"compileTimeout": 48, "versioning": false, "trackChanges": false},
		"ace.fontSize": 60,
	}})
	must(t, err)
	backfill, err := imp.RunAccount(ctx, oldReader.Hex(), true)
	must(t, err)
	if backfill.Status != "imported" || backfill.Features != 3 || backfill.Settings != 0 {
		t.Fatalf("feature backfill rewrote preferences: %+v", backfill)
	}
	readerFeatures, err := accountfeatures.ForUser(ctx, db, reader, 180)
	must(t, err)
	if readerFeatures.CompileTimeout != 217 || readerFeatures.Versioning || readerFeatures.TrackChanges {
		t.Fatalf("feature backfill did not preserve the current target override: %+v", readerFeatures)
	}
	backfill, err = imp.RunAccount(ctx, oldReader.Hex(), true)
	must(t, err)
	if backfill.Status != "already_imported" {
		t.Fatal("repeat account feature backfill is not idempotent")
	}
	prefs, err := preferences.New(db).Load(ctx, owner)
	must(t, err)
	if string(prefs.Settings["mode"]) != `"vim"` || string(prefs.Settings["fontSize"]) != "18" ||
		string(prefs.Settings["autoComplete"]) != "false" || string(prefs.Settings["lineHeight"]) != `"normal"` ||
		prefs.Settings["zotero"] != nil || !slices.Equal(prefs.LearnedWords, []string{"Graphème", "文献"}) ||
		!slices.Equal(prefs.InactiveTutorials, []string{"history-restore-promo", "review-mode", "workbench-consent"}) {
		t.Fatal("account did not preserve validated editor, spelling, or tutorial settings")
	}
	var postponed time.Time
	must(t, db.QueryRowContext(ctx, `SELECT postponed_until FROM syntrofic_tex.user_tutorials WHERE user_id=$1 AND tutorial_key='history-restore-promo'`, owner).Scan(&postponed))
	if !postponed.Equal(now.Add(24 * time.Hour)) {
		t.Fatal("default source postpone expiry changed")
	}
	prefs, err = preferences.New(db).Load(ctx, reader)
	must(t, err)
	if string(prefs.Settings["mode"]) != `"vim"` || string(prefs.Settings["fontSize"]) != "22" ||
		prefs.Locale != "de" || !slices.Equal(prefs.LearnedWords, []string{"new-dictionary"}) {
		t.Fatal("import overwrote a target account preference")
	}
	var tagged bool
	must(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_tag_members WHERE tag_id=$1 AND project_id=$2 AND user_id=$3)`, tokenTag.Hex(), legacyID, reader).Scan(&tagged))
	if !tagged {
		t.Fatal("established link member did not retain the project tag")
	}
	_, err = db.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_tags WHERE id=$1 AND user_id=$2`, emptyTag.Hex(), owner)
	must(t, err)
	again, err := imp.RunAccount(ctx, oldOwner.Hex(), true)
	must(t, err)
	if again.Status != "already_imported" {
		t.Fatal("a repeated import might recreate a removed personal tag")
	}

	mux := http.NewServeMux()
	service.Register(mux, func(r *http.Request) (string, bool) {
		id := r.Header.Get("X-Continuity-Test-Account")
		return id, id != ""
	})
	call := func(user, method, path, body string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-Continuity-Test-Account", user)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != expected {
			t.Fatalf("fixture request returned %d, expected %d", response.Code, expected)
		}
		return response
	}
	legacyPath := "/project/" + legacyID
	modernPath := "/project/" + modernID
	postToken := `{"token":"` + token + `"}`
	validate := call("", "POST", modernPath+"/share/validate", postToken, 200)
	guestCookies := validate.Result().Cookies()
	if len(guestCookies) != 1 {
		t.Fatal("existing modern link did not grant a scoped guest cookie")
	}
	guestRequest := httptest.NewRequest(http.MethodGet, modernPath, nil)
	guestRequest.AddCookie(guestCookies[0])
	guest, err := service.ResolveProjectGuest(ctx, guestRequest, modernID)
	must(t, err)
	if guest.Role != "readOnly" {
		t.Fatal("legacy modern alias granted more than original guest read access")
	}
	call(joiner, "POST", modernPath+"/share", postToken, 204)
	joined, err := service.OpenProject(ctx, joiner, modernID)
	must(t, err)
	if joined.PrivilegeLevel != "review" {
		t.Fatal("reusable link changed its established privilege")
	}
	ownerTokens := call(owner, "GET", legacyPath+"/tokens", "", 200)
	if !strings.Contains(ownerTokens.Body.String(), read) || !strings.Contains(ownerTokens.Body.String(), edit) {
		t.Fatal("original legacy link is missing from the owner dialog")
	}
	call(secondJoiner, "POST", "/read/"+read+"/grant", `{"confirmedByUser":true}`, 200)
	restricted, err := service.OpenProject(ctx, reader, legacyID)
	must(t, err)
	if !restricted.RestrictedTokenMember || restricted.PrivilegeLevel != "readOnly" {
		t.Fatal("original token member upgraded or lost its source restriction")
	}
	updated := call(owner, "POST", modernPath+"/sharing-link", `{"privileges":"readOnly"}`, 200)
	var newLink struct{ Token string }
	must(t, json.Unmarshal(updated.Body.Bytes(), &newLink))
	if newLink.Token == "" || newLink.Token == token {
		t.Fatal("owner has no native target URL")
	}
	call(secondJoiner, "POST", modernPath+"/share", postToken, 404)
	rejected := call("", "POST", modernPath+"/share/validate", postToken, 200)
	if len(rejected.Result().Cookies()) != 0 {
		t.Fatal("role change retained the imported alias")
	}
	if _, err := service.ResolveProjectGuest(ctx, guestRequest, modernID); !errors.Is(err, projects.ErrNotFound) {
		t.Fatal("changing link privilege did not revoke the existing guest grant")
	}
	call(secondJoiner, "POST", modernPath+"/share", `{"token":"`+newLink.Token+`"}`, 204)
	call(owner, "POST", legacyPath+"/settings/admin", `{"publicAccessLevel":"private"}`, 204)
	call(secondJoiner, "POST", "/read/"+read+"/grant", `{"confirmedByUser":true}`, 404)
	repeated, err := imp.Run(ctx, legacyID, true)
	must(t, err)
	if repeated.Status != "already_imported" || repeated.ShareLinks != 0 {
		t.Fatal("a repeated import might recreate a revoked link")
	}
	call(secondJoiner, "POST", "/read/"+read+"/grant", `{"confirmedByUser":true}`, 404)
}
