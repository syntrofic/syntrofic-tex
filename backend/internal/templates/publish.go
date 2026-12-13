package templates

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type publishForm struct {
	Form
	Build    string `json:"build"`
	Override bool   `json:"override"`
}

func (s *Service) publish(ctx context.Context, userID, projectID string, form publishForm) (string, error) {
	if !s.CanManage(userID) {
		return "", projects.ErrForbidden
	}
	if err := form.validate(); err != nil {
		return "", err
	}
	if form.Name == nil || !kernel.ValidObjectID(projectID) {
		return "", projects.ErrInvalid
	}
	// Check read access even when reporting a name conflict or missing build.
	if _, err := s.projects.OpenProject(ctx, userID, projectID); err != nil {
		return "", err
	}
	name := *form.Name
	if !form.Override {
		var exists bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM syntrofic_tex.templates WHERE name=$1)`, name).Scan(&exists)
		if err != nil {
			return "", err
		}
		if exists {
			return "", errConflict
		}
	}
	if form.Build == "" {
		return "", errNoBuild
	}
	snapshot, pdf, err := s.build(ctx, userID, projectID, form.Build)
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return "", errNoBuild
	}
	if snapshot.RootDocumentPath == "" {
		return "", errNoMain
	}
	encoded, err := encodeSnapshot(snapshot)
	if err != nil {
		return "", err
	}
	preview, thumbnail, err := s.render(ctx, userID, projectID, form.Build)
	if err != nil {
		return "", fmt.Errorf("render template previews: %w", err)
	}
	staged := []string{}
	commitStarted := false
	defer func() {
		if !commitStarted {
			s.projects.DiscardTemplatePreviews(staged...)
		}
	}()
	op := randomID()
	for _, image := range []struct {
		filename string
		data     []byte
	}{
		{"preview.jpg", preview},
		{"thumbnail.jpg", thumbnail},
	} {
		if !bytes.HasPrefix(image.data, []byte{0xff, 0xd8, 0xff}) {
			return "", errors.New("template renderer returned an invalid JPEG")
		}
		id, err := s.projects.StoreTemplatePreview(ctx, op+"-"+image.filename, image.filename, image.data)
		if id != "" {
			staged = append(staged, id)
		}
		if err != nil {
			return "", err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var templateID, priorPreview, priorThumbnail string
	err = tx.QueryRowContext(ctx, `
		SELECT id,preview_object_id,thumbnail_object_id FROM syntrofic_tex.templates WHERE name=$1 FOR UPDATE`, name).
		Scan(&templateID, &priorPreview, &priorThumbnail)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		templateID = randomID()
	case err != nil:
		return "", err
	case !form.Override:
		return "", errConflict
	}
	language := snapshot.SpellCheckLanguage
	if language == "" {
		// Compilations retained from before the gallery migration did not store language.
		language = "en_US"
	}
	if priorPreview == "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.templates
			(id,owner_id,source_project_id,name,category,language,license,author_markdown,description_markdown,
			 compiler,image_name,main_file,source_snapshot,pdf,preview_object_id,thumbnail_object_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			templateID, userID, projectID, name, valueOr(form.Category, "/templates/all"), language,
			valueOr(form.License, ""), valueOr(form.Author, ""), valueOr(form.Desc, ""), snapshot.Compiler,
			snapshot.ImageName, snapshot.RootDocumentPath, encoded, pdf, staged[0], staged[1])
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.templates
			   SET source_project_id=$2,category=$3,language=$4,license=$5,author_markdown=$6,description_markdown=$7,
			       compiler=$8,image_name=$9,main_file=$10,source_snapshot=$11,pdf=$12,preview_object_id=$13,
			       thumbnail_object_id=$14,version=version+1,updated_at=now()
			 WHERE id=$1`, templateID, projectID, valueOr(form.Category, "/templates/all"), language,
			valueOr(form.License, ""), valueOr(form.Author, ""), valueOr(form.Desc, ""), snapshot.Compiler,
			snapshot.ImageName, snapshot.RootDocumentPath, encoded, pdf, staged[0], staged[1])
	}
	if err != nil {
		return "", uniqueConflict(err)
	}
	if priorPreview != "" {
		rows, err := tx.QueryContext(ctx, `
			SELECT image_object_id FROM syntrofic_tex.template_image_refs WHERE template_id=$1`, templateID)
		if err != nil {
			return "", err
		}
		retired := []string{priorPreview, priorThumbnail}
		for rows.Next() {
			var objectID string
			if err := rows.Scan(&objectID); err != nil {
				_ = rows.Close()
				return "", err
			}
			retired = append(retired, objectID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return "", err
		}
		_ = rows.Close()
		if err := projects.QueueImageRetirementsTx(ctx, tx, retired...); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.template_image_refs WHERE template_id=$1`, templateID); err != nil {
			return "", err
		}
	}
	for _, objectID := range snapshotImageIDs(snapshot) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.template_image_refs(template_id, image_object_id)
			VALUES ($1, $2) ON CONFLICT DO NOTHING`, templateID, objectID); err != nil {
			return "", err
		}
	}
	actor, _ := iam.CurrentUser(ctx)
	ip := iam.ClientIPFromContext(ctx)
	info := map[string]string{"templateId": templateID, "name": name}
	if err := postgres.RecordAudit(ctx, tx, "user", userID, "publish-template", userID, actor.Email, ip, info); err != nil {
		return "", err
	}
	if err := postgres.RecordAudit(ctx, tx, "project", projectID, "publish-template", userID, actor.Email, ip, info); err != nil {
		return "", err
	}
	if err := postgres.RecordAudit(ctx, tx, "template", templateID, "publish-template", userID, actor.Email, ip, info); err != nil {
		return "", err
	}
	commitStarted = true
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if priorPreview != "" {
		s.projects.RetireTemplatePreviews(ctx, priorPreview, priorThumbnail)
	}
	return templateID, nil
}

func (s *Service) edit(ctx context.Context, userID, templateID string, form Form) (Details, error) {
	if !s.CanManage(userID) {
		return Details{}, projects.ErrForbidden
	}
	if !kernel.ValidObjectID(templateID) {
		return Details{}, projects.ErrNotFound
	}
	if err := form.validate(); err != nil {
		return Details{}, err
	}
	template, err := s.readDetails(ctx, s.db.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.templates
		   SET name=coalesce($2,name),category=coalesce($3,category),language=coalesce($4,language),
		       license=coalesce($5,license),author_markdown=coalesce($6,author_markdown),
		       description_markdown=coalesce($7,description_markdown),updated_at=now()
		 WHERE id=$1 RETURNING `+detailColumns, templateID, form.Name, form.Category, form.Language, form.License, form.Author, form.Desc), true)
	err = uniqueConflict(err)
	if err == nil {
		actor, _ := iam.CurrentUser(ctx)
		_ = postgres.RecordAudit(ctx, s.db, "user", userID, "edit-template", userID, actor.Email, iam.ClientIPFromContext(ctx), map[string]string{"templateId": templateID, "name": template.Name})
	}
	return template, err
}

func (s *Service) delete(ctx context.Context, userID, templateID, version string) error {
	if !s.CanManage(userID) {
		return projects.ErrForbidden
	}
	if !validVersion(version) {
		return projects.ErrNotFound
	}
	actor, _ := iam.CurrentUser(ctx)
	ip := iam.ClientIPFromContext(ctx)
	return s.removeTemplate(ctx, templateID, version, func(tx *sql.Tx, name string) error {
		return postgres.RecordAudit(ctx, tx, "user", userID, "delete-template", userID, actor.Email, ip, map[string]string{"templateId": templateID, "name": name})
	})
}

// DeleteAsAdmin removes the current template for a previously authorized site
// administrator. It writes the administrative audit in the same transaction.
func (s *Service) DeleteAsAdmin(ctx context.Context, templateID string, audit func(*sql.Tx, string) error) error {
	if audit == nil {
		return projects.ErrForbidden
	}
	return s.removeTemplate(ctx, templateID, "", audit)
}

func (s *Service) removeTemplate(ctx context.Context, templateID, version string, audit func(*sql.Tx, string) error) error {
	if !kernel.ValidObjectID(templateID) {
		return projects.ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		SELECT r.image_object_id
		  FROM syntrofic_tex.template_image_refs r
		  JOIN syntrofic_tex.templates t ON t.id = r.template_id
		 WHERE t.id=$1 AND ($2='' OR t.version::text=$2)`, templateID, version)
	if err != nil {
		return err
	}
	var retired []string
	for rows.Next() {
		var objectID string
		if err := rows.Scan(&objectID); err != nil {
			_ = rows.Close()
			return err
		}
		retired = append(retired, objectID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	var name, preview, thumbnail string
	err = tx.QueryRowContext(ctx, `
		DELETE FROM syntrofic_tex.templates WHERE id=$1 AND ($2='' OR version::text=$2)
		RETURNING name,preview_object_id,thumbnail_object_id`, templateID, version).Scan(&name, &preview, &thumbnail)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrNotFound
	}
	if err != nil {
		return err
	}
	retired = append(retired, preview, thumbnail)
	if err := projects.QueueImageRetirementsTx(ctx, tx, retired...); err != nil {
		return err
	}
	if audit != nil {
		if err := audit(tx, name); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.projects.RetireTemplatePreviews(ctx, preview, thumbnail)
	return nil
}

func snapshotImageIDs(snapshot projects.Snapshot) []string {
	var ids []string
	for _, file := range snapshot.Files {
		if file.Image == nil || file.Image.ObjectID == "" || slices.Contains(ids, file.Image.ObjectID) {
			continue
		}
		ids = append(ids, file.Image.ObjectID)
	}
	return ids
}
