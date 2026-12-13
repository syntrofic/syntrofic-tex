package legacyimport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (i *Importer) Run(ctx context.Context, id string, apply bool) (Result, error) {
	plan, err := i.build(ctx, id)
	if err != nil {
		return Result{Project: id}, err
	}
	result := plan.status()
	encoded, err := json.Marshal(plan)
	if err != nil {
		return result, errors.New("fingerprint source project")
	}
	fingerprint := sha256.Sum256(encoded)
	tx, err := i.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !apply})
	if err != nil {
		return result, errors.New("connect to target PostgreSQL")
	}
	defer tx.Rollback()
	if apply {
		// Serialize concurrent runs for this upstream project ID, including
		// different declared namespaces that might collide on the ID.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,369985))`, id); err != nil {
			return result, targetError("lock target project", err)
		}
	}
	if err := i.checkUsers(ctx, tx, plan.AuthorMapping, apply); err != nil {
		return result, err
	}
	status, err := i.checkTarget(ctx, tx, id, fingerprint[:])
	if err != nil {
		return result, err
	}
	if status == "already_imported" {
		result.Status = status
		if result.ShareLinks != 0 {
			result.ShareLinks, result.SharedAccounts = 0, 0
			result.SharingWarnings = append(result.SharingWarnings, "existing project sharing settings left in place")
		}
		return result, nil
	}
	if err := i.checkUsers(ctx, tx, plan.Sharing.mapping, apply); err != nil {
		return result, err
	}
	w := projectWriter{tx: tx, plan: plan, projects: i.projects, assets: map[string]projects.LegacyAttachment{}}
	if err := w.prepareAttachments(ctx, !apply); err != nil {
		i.projects.DiscardLegacyAttachments(w.images)
		return result, err
	}
	if !apply {
		if err := w.writeTags(ctx, true); err != nil {
			return result, targetError("check target project tags", err)
		}
		if err := w.writeSharing(ctx, true); err != nil {
			return result, targetError("check project sharing settings", err)
		}
		result.Status = "ready"
		return result, nil
	}
	if err := w.write(ctx, i.name, fingerprint[:]); err != nil {
		i.projects.DiscardLegacyAttachments(w.images)
		return result, targetError("write target project", err)
	}
	if err := tx.Commit(); err != nil {
		// A lost commit acknowledgement may still mean the transaction
		// succeeded. Resolve the marker before removing staged private assets.
		checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var stored []byte
		lookup := i.db.QueryRowContext(checkCtx, `SELECT fingerprint FROM syntrofic_tex.legacy_project_imports WHERE source=$1 AND project_id=$2`, i.name, id).Scan(&stored)
		switch {
		case lookup == nil && bytes.Equal(stored, fingerprint[:]):
			result.Status = "imported"
			return result, nil
		case errors.Is(lookup, sql.ErrNoRows):
			i.projects.DiscardLegacyAttachments(w.images)
		case len(w.images) > 0:
			slog.Warn("check target project after unconfirmed import commit; private attachments kept", "project", id)
		}
		return result, targetError("commit target project", err)
	}
	result.Status = "imported"
	return result, nil
}

func (i *Importer) checkTarget(ctx context.Context, tx *sql.Tx, id string, fingerprint []byte) (string, error) {
	var targetExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.projects WHERE id=$1)`, id).Scan(&targetExists); err != nil {
		return "", targetError("read target project", err)
	}
	if !targetExists {
		return "", nil
	}
	var priorSource string
	var priorFingerprint []byte
	err := tx.QueryRowContext(ctx, `SELECT source,fingerprint FROM syntrofic_tex.legacy_project_imports WHERE project_id=$1`, id).Scan(&priorSource, &priorFingerprint)
	if errors.Is(err, sql.ErrNoRows) || err == nil && priorSource != i.name {
		return "", errors.New("target project ID already belongs to another project or source")
	}
	if err != nil {
		return "", targetError("read import record", err)
	}
	if !bytes.Equal(priorFingerprint, fingerprint) {
		return "", errors.New("upstream project or account mapping changed since import")
	}
	return "already_imported", nil
}

func (i *Importer) checkUsers(ctx context.Context, tx *sql.Tx, targets map[string]string, apply bool) error {
	for _, source := range sortedKeys(targets) {
		var issuer string
		var hasSubject bool
		user := targets[source]
		query := `SELECT issuer, subject <> '' FROM syntrofic_tex.users WHERE id=$1`
		if apply {
			query += ` FOR KEY SHARE`
		}
		err := tx.QueryRowContext(ctx, query, user).Scan(&issuer, &hasSubject)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("target account %s for source identity %s does not exist", user, source)
		}
		if err != nil {
			return targetError("validate target account", err)
		}
		if issuer != i.issuer || !hasSubject {
			return fmt.Errorf("target account %s does not belong to the configured Casdoor issuer", user)
		}
	}
	return nil
}

func targetError(action string, err error) error {
	if code := postgres.PgCode(err); code != "" {
		return fmt.Errorf("%s (SQLSTATE %s)", action, code)
	}
	return fmt.Errorf("%s: %w", action, err)
}

type projectWriter struct {
	tx       *sql.Tx
	plan     *importPlan
	projects *projects.Service
	assets   map[string]projects.LegacyAttachment
	images   []string
}

func assetKey(item entry) string { return item.Name + "\x00" + item.DataDigest }

func (w *projectWriter) prepareAttachments(ctx context.Context, dryRun bool) error {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	for _, v := range w.plan.History {
		for _, e := range v.Tree {
			if e.Kind != "file" {
				continue
			}
			key := assetKey(e)
			if _, ok := w.assets[key]; ok {
				continue
			}
			result, err := w.projects.PrepareLegacyAttachment(ctx, stableID(w.plan.ID, key, hex.EncodeToString(token[:])), e.Name, e.Data, dryRun)
			if result.ImageObject != "" {
				w.images = append(w.images, result.ImageObject)
			}
			if err != nil {
				return fmt.Errorf("prepare attachment %s: %w", e.ID, err)
			}
			w.assets[key] = result
		}
	}
	return nil
}

func (w *projectWriter) write(ctx context.Context, source string, fingerprint []byte) error {
	p := w.plan
	current := p.History[len(p.History)-1]
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.projects
		(id,owner_id,name,compiler,image_name,spell_check_language,reference_format,png2pdf,last_updated_by,last_updated,revision)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),$10,$11)`, p.ID, p.Owner, p.Name, p.Compiler, p.Image, p.Spell, p.Reference, p.PNGToPDF, p.UpdatedBy, p.Updated, current.Number); err != nil {
		return err
	}
	for _, m := range p.Members {
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role,archived,trashed) VALUES ($1,$2,$3,$4,$5)`, p.ID, m.ID, m.Role, m.Archived, m.Trashed); err != nil {
			return err
		}
	}
	if err := w.writeSharing(ctx, false); err != nil {
		return err
	}
	if err := w.writeTags(ctx, false); err != nil {
		return err
	}
	if len(p.Tracking) > 0 {
		encoded, err := json.Marshal(p.Tracking)
		if err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.review_tracking_settings (project_id,enabled) VALUES ($1,$2::jsonb)`, p.ID, encoded); err != nil {
			return err
		}
	}
	for _, e := range p.Tree {
		body, asset := entryValues(e)
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_entries(project_id,id,parent_id,kind,name,body,asset,version,created_at)
		VALUES ($1,$2,NULLIF($3,''),$4,$5,$6,$7,$8,$9)`, p.ID, e.ID, e.Parent, e.Kind, e.Name, body, asset, e.Version, e.Created); err != nil {
			return err
		}
		if e.Kind != "file" {
			continue
		}
		attachment := w.assets[assetKey(e)]
		if attachment.ImageObject != "" {
			if err := projects.UpsertBlobTx(ctx, w.tx, attachment.ImageObject, int64(attachment.ByteSize)); err != nil {
				return err
			}
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_attachments(project_id,entry_id,git_hash,content_type,content,image_object_id,byte_size,content_sha256)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,NULLIF($8,''))`, p.ID, e.ID, e.Hash, attachment.ContentType, attachment.Content, attachment.ImageObject, attachment.ByteSize, attachment.ContentSHA256); err != nil {
			return err
		}
	}
	if _, err := w.tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET root_doc_id=NULLIF($2,''), main_bibliography_doc_id=NULLIF($3,'') WHERE id=$1`, p.ID, p.Root, p.Bibliography); err != nil {
		return err
	}
	if err := w.writeDiscussions(ctx); err != nil {
		return err
	}
	if err := w.writeHistory(ctx); err != nil {
		return err
	}
	// The editor history trigger defaults omitted metadata from the live tree.
	// Populate the live links only after historical rows carry their own facts.
	for _, e := range p.Tree {
		if e.Linked == nil {
			continue
		}
		metadata, err := encodeLinked(e)
		if err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET linked_reference=$3::jsonb
			WHERE (project_id,id)=($1,$2)`, p.ID, e.ID, metadata); err != nil {
			return err
		}
	}
	_, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.legacy_project_imports(source,project_id,fingerprint) VALUES ($1,$2,$3)`, source, p.ID, fingerprint)
	return err
}

func entryValues(e entry) (body, asset any) {
	switch e.Kind {
	case "doc":
		return e.Body, nil
	case "file":
		return nil, "project-attachment"
	default:
		return nil, nil
	}
}

func (w *projectWriter) writeHistory(ctx context.Context) error {
	p := w.plan
	active := map[string]entry{}
	activeReviews := map[string]entry{}
	threads := p.firstThreadMessages()
	for idx, v := range p.History {
		var first string
		if len(v.Authors) > 0 {
			first = v.Authors[0]
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.history_revisions(project_id,version,name,root_doc_id,main_bibliography_doc_id,author_id,changed_at,origin)
		VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,$8::jsonb)`, p.ID, v.Number, p.Name, v.Root, v.Bibliography, first, v.Time, nullableJSON(v.Origin)); err != nil {
			return err
		}
		for idx, author := range v.Authors {
			if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.legacy_history_authors(project_id,version,ordinal,author_id) VALUES ($1,$2,$3,$4)`, p.ID, v.Number, idx, author); err != nil {
				return err
			}
		}
		next := make(map[string]entry, len(v.Tree))
		for _, e := range v.Tree {
			next[e.ID] = e
		}
		for id, before := range active {
			after, exists := next[id]
			if exists && sameEntry(before, after) {
				continue
			}
			if _, err := w.tx.ExecContext(ctx, `UPDATE syntrofic_tex.history_entries SET until_version=$3 WHERE project_id=$1 AND entry_id=$2 AND until_version IS NULL`, p.ID, id, v.Number); err != nil {
				return err
			}
		}
		for _, e := range v.Tree {
			if old, ok := active[e.ID]; ok && sameEntry(old, e) {
				continue
			}
			body, asset := entryValues(e)
			a := w.assets[assetKey(e)]
			if a.ImageObject != "" {
				if err := projects.UpsertBlobTx(ctx, w.tx, a.ImageObject, int64(a.ByteSize)); err != nil {
					return err
				}
			}
			var histSize any
			if e.Kind == "file" {
				histSize = a.ByteSize
			}
			metadata, err := encodeLinked(e)
			if err != nil {
				return err
			}
			if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.history_entries
			(project_id,entry_id,since_version,parent_id,kind,name,body,asset,doc_version,created_at,git_hash,content_type,content,image_object_id,byte_size,content_sha256,linked_reference)
			VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9,$10,NULLIF($11,''),NULLIF($12,''),$13,NULLIF($14,''),$15,NULLIF($16,''),$17::jsonb)`,
				p.ID, e.ID, v.Number, e.Parent, e.Kind, e.Name, body, asset, e.Version, e.Created, e.Hash, a.ContentType, a.Content, a.ImageObject, histSize, a.ContentSHA256, metadata); err != nil {
				return err
			}
		}
		active = next
		var err error
		activeReviews, err = w.writeReviewHistory(ctx, v, activeReviews, threads, idx == len(p.History)-1)
		if err != nil {
			return err
		}
	}
	for _, label := range p.Labels {
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.history_labels(id,project_id,version,user_id,comment,created_at)
		VALUES ($1,$2,$3,NULLIF($4,''),$5,$6)`, label.ID.Hex(), p.ID, label.Version, p.AuthorMapping[sourceKey(label.User)], label.Comment, label.Created); err != nil {
			return err
		}
	}
	return nil
}

func sameEntry(a, b entry) bool {
	return a.Parent == b.Parent && a.Kind == b.Kind && a.Name == b.Name && a.Body == b.Body && a.DataDigest == b.DataDigest && a.Version == b.Version && sameLink(a.Linked, b.Linked)
}

func encodeLinked(e entry) ([]byte, error) {
	if e.Linked == nil {
		return nil, nil
	}
	return json.Marshal(e.Linked)
}

func nullableJSON(value json.RawMessage) any {
	if len(value) == 0 {
		return nil
	}
	return value
}
