package permission

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"
)

// documentOwnerSQL mirrors documentResource's OwnerUserID: user_id, else created_by.
const documentOwnerSQL = "COALESCE(NULLIF(TRIM(document.user_id), ''), NULLIF(TRIM(document.created_by), ''))"

// documentReadPlan says, per dataset, whether the caller reads every document
// (tenant member of a team dataset) or only the documents they own.
type documentReadPlan struct {
	allDocuments []string
	ownDocuments []string
	userID       string
}

func (p documentReadPlan) unrestricted() bool {
	return len(p.ownDocuments) == 0 && len(p.allDocuments) > 0
}

func (p documentReadPlan) scope() QueryScope {
	if len(p.allDocuments) == 0 && len(p.ownDocuments) == 0 {
		return QueryScope{}
	}
	return QueryScope{apply: func(query *gorm.DB) *gorm.DB {
		var clauses []string
		var args []interface{}
		if len(p.allDocuments) > 0 {
			clauses = append(clauses, "(document.kb_id IN ? AND "+documentOwnerSQL+" IS NOT NULL)")
			args = append(args, p.allDocuments)
		}
		if len(p.ownDocuments) > 0 {
			clauses = append(clauses, "(document.kb_id IN ? AND "+documentOwnerSQL+" = ?)")
			args = append(args, p.ownDocuments, p.userID)
		}
		return query.Where("("+strings.Join(clauses, " OR ")+")", args...)
	}}
}

// documentReadPlan evaluates documentResource for a whole dataset at once.
// Upstream asserts this hook in ListReadableDocumentIDs but never implements
// it, so every retrieval enumerated and checked each document (~16 s on 365k).
// supported=false sends the caller to the enumerating path.
func (p *communityPolicy) documentReadPlan(ctx context.Context, datasetIDs []string) (documentReadPlan, bool, error) {
	userID := strings.TrimSpace(UserIDFromContext(ctx))
	if userID == "" {
		return documentReadPlan{}, true, ErrUnauthenticated
	}
	source, ok := p.source.(*databaseSource)
	if !ok || source.db == nil || tenantRoleMembershipEnabled(source.db) {
		return documentReadPlan{}, false, nil
	}
	refs := make([]ResourceRef, 0, len(datasetIDs))
	for _, id := range datasetIDs {
		refs = append(refs, ResourceRef{Kind: ResourceKindDataset, ID: id})
	}
	eval := newEvaluation(p.source)
	if err := eval.loadResources(ctx, refs); err != nil {
		return documentReadPlan{}, true, err
	}
	plan := documentReadPlan{userID: userID}
	for _, ref := range refs {
		if err := eval.checkResource(ctx, ref, OperationRead); err != nil {
			return documentReadPlan{}, true, err
		}
		dataset, err := eval.getResource(ref)
		if err != nil {
			return documentReadPlan{}, true, err
		}
		switch dataset.Visibility {
		case VisibilityPrivate:
			plan.ownDocuments = append(plan.ownDocuments, ref.ID)
		case VisibilityTenant:
			requirement := dataset.TenantRequirement
			if requirement == "" {
				requirement = TenantNormalMember
			}
			err := eval.checkTenantForUser(ctx, userID, dataset.TenantID, requirement)
			switch {
			case err == nil:
				plan.allDocuments = append(plan.allDocuments, ref.ID)
			case errors.Is(err, ErrMembershipNotFound):
				plan.ownDocuments = append(plan.ownDocuments, ref.ID)
			default:
				return documentReadPlan{}, true, err
			}
		default:
			return documentReadPlan{}, false, nil
		}
	}
	return plan, true, nil
}

func (p *communityPolicy) documentReadScope(ctx context.Context, datasetIDs []string) (QueryScope, bool, error) {
	plan, supported, err := p.documentReadPlan(ctx, datasetIDs)
	if err != nil || !supported {
		return QueryScope{}, supported, err
	}
	return plan.scope(), true, nil
}

// AllDocumentsReadable reports whether the current user may read every
// document of every dataset, so callers can skip the per-document ID filter.
// Any doubt (unsupported policy, private dataset, non-member) returns false.
func AllDocumentsReadable(ctx context.Context, db *gorm.DB, datasetIDs []string) (bool, error) {
	ids := uniqueStringValues(trimmedValues(datasetIDs))
	if len(ids) == 0 {
		return false, nil
	}
	policy, ok := NewDatabaseChecker(db).policy.(*communityPolicy)
	if !ok {
		return false, nil
	}
	plan, supported, err := policy.documentReadPlan(ctx, ids)
	if err != nil || !supported {
		return false, err
	}
	return plan.unrestricted(), nil
}

func trimmedValues(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
