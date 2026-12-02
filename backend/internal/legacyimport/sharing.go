package legacyimport

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type sourceLegacyLinks struct {
	Tokens struct {
		Read   string `bson:"readOnly"`
		Edit   string `bson:"readAndWrite"`
		Prefix string `bson:"readAndWritePrefix"`
	} `bson:"tokens"`
	Readers []bson.ObjectID `bson:"tokenAccessReadOnly_refs"`
	Editors []bson.ObjectID `bson:"tokenAccessReadAndWrite_refs"`
}

type sourceReusableLink struct {
	ID        bson.ObjectID `bson:"_id"`
	Digest    string        `bson:"tokenHmac"`
	Privilege bson.RawValue `bson:"privileges"`
}

type projectSharing struct {
	legacy   *sourceLegacyLinks
	reusable *sourceReusableLink
	members  []member
	mapping  map[string]string
	tags     []sourceTag
	warnings []string
}

func (s projectSharing) linkCount() int {
	count := 0
	if s.legacy != nil {
		count += 2
	}
	if s.reusable != nil {
		count++
	}
	return count
}

func (i *Importer) readSharing(ctx context.Context, plan *importPlan, project sourceProject) error {
	if project.PublicAccess == "readOnly" || project.PublicAccess == "readAndWrite" {
		plan.Sharing.warnings = append(plan.Sharing.warnings, "unrestricted public project access has no equivalent")
	}
	if !i.projects.SharesEnabled() {
		if project.PublicAccess == "tokenBased" {
			plan.Sharing.warnings = append(plan.Sharing.warnings, "sharing key absent; source link access omitted")
		}
		return nil
	}
	if project.PublicAccess == "tokenBased" {
		if err := i.readLegacySharing(ctx, plan, project); err != nil {
			return err
		}
	}
	// Do not retrieve email invitations, subscription-scoped grants, encrypted
	// tokens or reusable links whose source expiry and validity we cannot match.
	links, err := query[sourceReusableLink](ctx, i.source, "projectInvites", bson.M{
		"projectId": project.ID, "reusable": true, "email": nil, "subscriptionId": nil, "expires": nil,
		"privileges": bson.M{"$in": []string{"readOnly", "review", "readAndWrite"}},
	}, "_id", "privileges", "tokenHmac")
	if err != nil {
		return err
	}
	restricted, err := i.source.Collection("projectInvites").CountDocuments(ctx, bson.M{
		"projectId": project.ID, "reusable": true,
		"$or": []bson.M{{"subscriptionId": bson.M{"$ne": nil}}, {"expires": bson.M{"$ne": nil}}},
	})
	if err != nil {
		return errors.New("check source reusable sharing restrictions")
	}
	if restricted > 0 {
		plan.Sharing.warnings = append(plan.Sharing.warnings, "subscription-scoped or time-limited reusable sharing links omitted")
	}
	if len(links) > 1 {
		plan.Sharing.warnings = append(plan.Sharing.warnings, "ambiguous reusable sharing links omitted")
	}
	if len(links) == 1 {
		digest, err := hex.DecodeString(links[0].Digest)
		if err != nil || len(digest) != 32 || links[0].ID.IsZero() {
			plan.Sharing.warnings = append(plan.Sharing.warnings, "unrecognized reusable sharing link omitted")
		} else {
			plan.Sharing.reusable = &links[0]
		}
	}
	return nil
}

func (i *Importer) readLegacySharing(ctx context.Context, plan *importPlan, project sourceProject) error {
	var legacy sourceLegacyLinks
	err := i.source.Collection("projects").FindOne(ctx, bson.M{"_id": project.ID}, options.FindOne().SetProjection(projection(
		"tokens.readOnly", "tokens.readAndWrite", "tokens.readAndWritePrefix", "tokenAccessReadOnly_refs", "tokenAccessReadAndWrite_refs",
	))).Decode(&legacy)
	if err != nil {
		return errors.New("read legacy project sharing settings")
	}
	if !projects.ValidLegacyShareToken(legacy.Tokens.Read, true) || !projects.ValidLegacyShareToken(legacy.Tokens.Edit, false) ||
		legacy.Tokens.Prefix != strings.TrimRight(legacy.Tokens.Edit, "abcdefghijklmnopqrstuvwxyz") {
		plan.Sharing.warnings = append(plan.Sharing.warnings, "incomplete or unrecognized legacy sharing URLs omitted")
		return nil
	}
	plan.Sharing.legacy = &legacy
	plan.Sharing.mapping = map[string]string{}
	seen := make(map[string]bool, len(plan.Members))
	for _, direct := range plan.Members {
		seen[direct.ID] = true
	}
	unmapped := false
	for _, sharing := range []struct {
		ids  []bson.ObjectID
		role string
	}{{legacy.Editors, "readAndWrite"}, {legacy.Readers, "readOnly"}} {
		for _, id := range sharing.ids {
			source := id.Hex()
			user := i.users[source]
			if user == "" {
				unmapped = true
				continue
			}
			if seen[user] {
				continue // Direct membership has priority in the source too.
			}
			seen[user] = true
			plan.Sharing.mapping[source] = user
			plan.Sharing.members = append(plan.Sharing.members, member{
				ID: user, Role: sharing.role, Archived: slices.Contains(project.Archived, id), Trashed: slices.Contains(project.Trashed, id),
			})
		}
	}
	if unmapped {
		plan.Sharing.warnings = append(plan.Sharing.warnings, "unmapped link members omitted")
	}
	if len(plan.Sharing.mapping) > 0 {
		plan.Sharing.tags, err = i.readSourceTags(ctx, bson.M{"project_ids": plan.ID, "user_id": bson.M{"$in": sortedKeys(plan.Sharing.mapping)}})
	}
	return err
}

func (w *projectWriter) writeSharing(ctx context.Context, dryRun bool) error {
	p := w.plan
	sharing := p.Sharing
	if sharing.legacy != nil {
		tokens := sharing.legacy.Tokens
		if err := w.projects.ImportLegacyLinks(ctx, w.tx, p.ID, tokens.Read, tokens.Edit, tokens.Prefix, dryRun); err != nil {
			return err
		}
		if !dryRun {
			for _, m := range sharing.members {
				if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role,archived,trashed)
					VALUES ($1,$2,$3,$4,$5)`, p.ID, m.ID, m.Role, m.Archived, m.Trashed); err != nil {
					return err
				}
				if _, err := w.tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_members (project_id,user_id) VALUES ($1,$2)`, p.ID, m.ID); err != nil {
					return err
				}
			}
		}
	}
	if sharing.reusable != nil {
		link := sharing.reusable
		role, _ := link.Privilege.StringValueOK()
		if err := w.projects.ImportReusableLink(ctx, w.tx, p.ID, link.ID.Hex(), role, link.Digest, dryRun); err != nil {
			return err
		}
	}
	for _, tag := range sharing.tags {
		if err := writeTag(ctx, w.tx, tag, sharing.mapping[tag.User], p.ID, dryRun); err != nil {
			return err
		}
	}
	return nil
}
