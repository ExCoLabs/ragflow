//go:build !enterprise

package permission

import (
	"context"
	"net/url"
	"slices"
	"testing"

	"ragflow/internal/entity"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// The SQL document scope must admit exactly what per-document evaluation admits.
func TestDocumentReadScopeMatchesPerDocumentEvaluation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+url.QueryEscape(t.Name())+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&entity.Knowledgebase{}, &entity.Document{}, &entity.UserTenant{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	valid, disabled := string(entity.StatusValid), "0"
	datasets := []entity.Knowledgebase{
		{ID: "team", UserID: "kb-owner", TenantID: "t1", CreatedBy: "kb-owner", Permission: string(entity.TenantPermissionTeam), Status: &valid},
		{ID: "private", UserID: "kb-owner", TenantID: "t1", CreatedBy: "kb-owner", Permission: string(entity.TenantPermissionMe), Status: &valid},
		{ID: "team-owner-not-member", UserID: "lone-owner", TenantID: "t2", CreatedBy: "lone-owner", Permission: string(entity.TenantPermissionTeam), Status: &valid},
		{ID: "inactive", UserID: "kb-owner", TenantID: "t1", CreatedBy: "kb-owner", Permission: string(entity.TenantPermissionTeam), Status: &disabled},
	}
	docs := []entity.Document{
		{ID: "team-a", KbID: "team", UserID: "kb-owner", CreatedBy: "kb-owner", Status: &valid},
		{ID: "team-b", KbID: "team", UserID: "member", CreatedBy: "member", Status: &valid},
		{ID: "team-c", KbID: "team", UserID: "", CreatedBy: "outsider", Status: &valid},
		{ID: "team-off", KbID: "team", UserID: "member", CreatedBy: "member", Status: &disabled},
		{ID: "private-own", KbID: "private", UserID: "kb-owner", CreatedBy: "kb-owner", Status: &valid},
		{ID: "private-other", KbID: "private", UserID: "member", CreatedBy: "member", Status: &valid},
		{ID: "private-created", KbID: "private", UserID: " ", CreatedBy: "kb-owner", Status: &valid},
		{ID: "lone-own", KbID: "team-owner-not-member", UserID: "lone-owner", CreatedBy: "lone-owner", Status: &valid},
		{ID: "lone-other", KbID: "team-owner-not-member", UserID: "someone", CreatedBy: "someone", Status: &valid},
		{ID: "inactive-a", KbID: "inactive", UserID: "kb-owner", CreatedBy: "kb-owner", Status: &valid},
	}
	for i := range docs {
		docs[i].ParserConfig = entity.JSONMap{}
	}
	members := []entity.UserTenant{
		{ID: "m1", UserID: "kb-owner", TenantID: "t1", Role: string(RoleOwner), Status: &valid},
		{ID: "m2", UserID: "member", TenantID: "t1", Role: string(RoleNormal), Status: &valid},
		{ID: "m3", UserID: "invited", TenantID: "t1", Role: "invite", Status: &valid},
		{ID: "m4", UserID: "t2-boss", TenantID: "t2", Role: string(RoleOwner), Status: &valid},
	}
	for _, rows := range []interface{}{&datasets, &docs, &members} {
		if err := db.Create(rows).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for _, tenantID := range []string{"t1", "t2"} {
		if err := prepareEnterpriseDatabaseSourceFixture(db, tenantID); err != nil {
			t.Fatalf("prepare fixture: %v", err)
		}
	}

	checker := newCommunityDatabaseChecker(db)
	// Upstream's fallback: dataset read check, then per-document evaluation.
	enumerate := func(ctx context.Context, datasetID string) ([]string, error) {
		if err := checker.CheckResource(ctx, ResourceRef{Kind: ResourceKindDataset, ID: datasetID}, OperationRead); err != nil {
			return nil, err
		}
		scope, err := checker.Scope(ctx, ScopeQuery{Kind: ResourceKindDocument, Parent: ResourceRef{Kind: ResourceKindDataset, ID: datasetID}, Operation: OperationRead})
		if err != nil {
			return nil, err
		}
		var ids []string
		err = db.Table("document").Where("kb_id = ? AND status = ? AND id IN ?", datasetID, valid, append(scope.ResourceIDs, "")).
			Order("id").Pluck("id", &ids).Error
		return ids, err
	}

	for _, user := range []string{"kb-owner", "member", "invited", "outsider", "lone-owner", "someone", "t2-boss"} {
		for _, dataset := range datasets {
			ctx := WithIdentity(context.Background(), user, "t1")
			want, wantErr := enumerate(ctx, dataset.ID)
			got, gotErr := ListReadableDocumentIDs(ctx, db, []string{dataset.ID}, nil)
			slices.Sort(got)
			if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && gotErr.Error() != wantErr.Error()) {
				t.Errorf("%s on %s: error %v, per-document evaluation %v", user, dataset.ID, gotErr, wantErr)
				continue
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s on %s: SQL scope %v, per-document evaluation %v", user, dataset.ID, got, want)
			}

			// The document list asks the checker for a query scope of the dataset's documents.
			listScope, listErr := checker.QueryScope(ctx, ScopeQuery{Kind: ResourceKindDocument, Parent: ResourceRef{Kind: ResourceKindDataset, ID: dataset.ID}, Operation: OperationRead})
			if (wantErr == nil) != (listErr == nil) {
				t.Errorf("%s on %s: list scope error %v, per-document evaluation %v", user, dataset.ID, listErr, wantErr)
			} else if listErr == nil {
				var listed []string
				if err := listScope.Apply(db.Table("document").Where("document.kb_id = ? AND document.status = ?", dataset.ID, valid)).
					Order("document.id").Pluck("document.id", &listed).Error; err != nil {
					t.Fatalf("list scope query: %v", err)
				}
				if !slices.Equal(listed, want) {
					t.Errorf("%s on %s: list scope %v, per-document evaluation %v", user, dataset.ID, listed, want)
				}
			}

			all, err := AllDocumentsReadable(ctx, db, []string{dataset.ID})
			if wantErr != nil {
				if err == nil {
					t.Errorf("%s on %s: AllDocumentsReadable must fail like the dataset check", user, dataset.ID)
				}
				continue
			}
			var total int64
			db.Table("document").Where("kb_id = ? AND status = ?", dataset.ID, valid).Count(&total)
			if all && int64(len(want)) != total {
				t.Errorf("%s on %s: AllDocumentsReadable=true but only %d/%d documents readable", user, dataset.ID, len(want), total)
			}
		}
	}

	// The owner of a team dataset outside its tenant reads only their own documents.
	if all, err := AllDocumentsReadable(WithIdentity(context.Background(), "lone-owner", "t1"), db, []string{"team-owner-not-member"}); err != nil || all {
		t.Fatalf("non-member dataset owner: AllDocumentsReadable = %v, %v; want false", all, err)
	}
	if ids, err := ListReadableDocumentIDs(WithIdentity(context.Background(), "lone-owner", "t1"), db, []string{"team-owner-not-member"}, nil); err != nil || !slices.Equal(ids, []string{"lone-own"}) {
		t.Fatalf("non-member dataset owner: readable = %v, %v; want [lone-own]", ids, err)
	}
	ctx := WithIdentity(context.Background(), "member", "t1")
	if all, err := AllDocumentsReadable(ctx, db, []string{"team"}); err != nil || !all {
		t.Fatalf("team member on team dataset: AllDocumentsReadable = %v, %v; want true", all, err)
	}
	if all, err := AllDocumentsReadable(WithIdentity(context.Background(), "kb-owner", "t1"), db, []string{"team", "private"}); err != nil || all {
		t.Fatalf("a private dataset in the set must keep the doc filter: got %v, %v", all, err)
	}
}
