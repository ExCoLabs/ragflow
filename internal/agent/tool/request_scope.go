package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ragflow/internal/agent/runtime"
	"ragflow/internal/dao"
	"ragflow/internal/entity"
	"ragflow/internal/permission"
	permissionresponse "ragflow/internal/permission/response"

	"gorm.io/gorm"
)

type scopedDocument struct {
	datasetID    string
	documentID   string
	documentName string
}

type scopedDocumentChecker interface {
	checkDocumentScope(context.Context, *gorm.DB, string, string) (scopedDocument, error)
}

// scopeArgError marks request-scope argument problems the model can fix by
// retrying the tool with valid arguments (a document_id taken verbatim from a
// scoped retrieval result). Callers surface these as tool output instead of
// aborting the run; unexpected lookup failures stay plain errors.
type scopeArgError struct{ msg string }

func (e *scopeArgError) Error() string { return e.msg }

func authorizeRetrievalDatasets(ctx context.Context, db *gorm.DB, datasetIDs []string) (context.Context, error) {
	// Dataset authorization must use the caller identity established by the
	// agent run, not req.UserID, which is a configurable per-user memory filter.
	userID := permission.UserIDFromContext(ctx)
	if state, stateErr := runtime.GetStateFromContext(ctx); stateErr == nil && state != nil {
		runtimeUserID, _ := state.GetSysString("user_id")
		if runtimeUserID = strings.TrimSpace(runtimeUserID); runtimeUserID != "" {
			if userID != "" && userID != runtimeUserID {
				return ctx, permission.ErrIdentityMismatch
			}
			userID = runtimeUserID
		}
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ctx, permission.ErrUnauthenticated
	}
	tenantID := canvasTenantID(ctx)
	contextTenantID := permission.TenantIDFromContext(ctx)
	if contextTenantID != "" && tenantID != "" && contextTenantID != tenantID {
		return ctx, permission.ErrIdentityMismatch
	}
	if permission.UserIDFromContext(ctx) == "" || contextTenantID == "" {
		if contextTenantID == "" {
			contextTenantID = tenantID
		}
		ctx = permission.WithIdentity(ctx, userID, contextTenantID)
	}
	if err := CheckCanvasDependencies(ctx, db, permission.ResourceKindDataset, datasetIDs); err != nil {
		_, permissionErr := permissionresponse.Normalize(err)
		return ctx, permissionErr
	}
	refs := make([]permission.ResourceRef, 0, len(datasetIDs))
	for _, datasetID := range datasetIDs {
		refs = append(refs, permission.ResourceRef{Kind: permission.ResourceKindDataset, ID: datasetID})
	}
	if err := permission.CheckResources(ctx, permission.NewDatabaseChecker(db), refs, permission.OperationUse); err != nil {
		_, permissionErr := permissionresponse.Normalize(err)
		return ctx, permissionErr
	}
	return ctx, nil
}

func (a *NLPRetrievalAdapter) checkDocumentScope(ctx context.Context, db *gorm.DB, documentID, datasetID string) (scopedDocument, error) {
	scope := runtime.RequestScopeFromContext(ctx)
	if a == nil || db == nil || !scope.HasFilters() {
		return scopedDocument{}, fmt.Errorf("document scope checker is unavailable")
	}
	doc, err := dao.NewDocumentDAO().GetByID(ctx, db, documentID)
	if err != nil || doc == nil || doc.Status == nil || *doc.Status != string(entity.StatusValid) {
		return scopedDocument{}, &scopeArgError{"this document_id is unavailable; retry with document_id from the retrieval result"}
	}
	if _, err := authorizeRetrievalDatasets(ctx, db, []string{doc.KbID}); err != nil {
		return scopedDocument{}, err
	}
	applies, err := scope.AppliesTo([]string{doc.KbID})
	if err != nil || !applies || (datasetID != "" && datasetID != doc.KbID) {
		return scopedDocument{}, &scopeArgError{"document is outside the selected dataset scope; retry with document_id from the retrieval result"}
	}
	// Authorize against the floor filter: document tools must accept any
	// document a declared-relaxable retrieval could legitimately return,
	// while keys the request did not relax still bound the result.
	if floor := scope.FloorFilter(); floor != nil {
		ids, err := a.resolveHardScope(ctx, floor, []string{doc.ID}, []string{doc.KbID}, "request document")
		if err != nil {
			return scopedDocument{}, err
		}
		for _, id := range ids {
			if id == doc.ID {
				name := ""
				if doc.Name != nil {
					name = *doc.Name
				}
				return scopedDocument{datasetID: doc.KbID, documentID: doc.ID, documentName: name}, nil
			}
		}
		return scopedDocument{}, &scopeArgError{"document does not match the request filters; retry with document_id from the retrieval result"}
	}
	name := ""
	if doc.Name != nil {
		name = *doc.Name
	}
	return scopedDocument{datasetID: doc.KbID, documentID: doc.ID, documentName: name}, nil
}

func authorizeScopedMCP(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	if !runtime.RequestScopeFromContext(ctx).HasFilters() {
		return raw, nil
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return nil, &scopeArgError{"invalid document tool arguments"}
	}
	switch name {
	case "document_search", "document_read", "file_sheets", "file_preview", "file_query":
	default:
		// Unrelated MCP tools (CRM lookups, calculators) carry no dataset
		// identity and cannot bypass the scope; only document-shaped
		// arguments would smuggle a dataset reference past enforcement.
		for _, key := range []string{"document_id", "document_name", "dataset_id", "kb_id"} {
			if _, exists := args[key]; exists {
				return nil, &scopeArgError{fmt.Sprintf("tool %q does not accept document or dataset arguments; call it without them", name)}
			}
		}
		return raw, nil
	}
	docID, ok := args["document_id"].(string)
	if !ok || strings.TrimSpace(docID) == "" {
		return nil, &scopeArgError{"document_id is required: reuse a document_id exactly as returned by the retrieval tool result"}
	}
	datasetID := ""
	if value, exists := args["dataset_id"]; exists {
		datasetID, ok = value.(string)
		if !ok {
			return nil, &scopeArgError{"dataset_id must be a string taken from the retrieval result"}
		}
	}
	svc := GetRetrievalService()
	// The runtime registry may hold a bridge adapter; scope checks live on the
	// concrete retrieval service it wraps.
	if unwrapper, ok := svc.(interface{ Unwrap() RetrievalService }); ok {
		svc = unwrapper.Unwrap()
	}
	checker, ok := svc.(scopedDocumentChecker)
	if !ok {
		return nil, fmt.Errorf("document scope checker is not configured")
	}
	trusted, err := checker.checkDocumentScope(ctx, dao.DB, docID, datasetID)
	if err != nil {
		return nil, err
	}
	if trusted.datasetID == "" || trusted.documentID == "" {
		return nil, &scopeArgError{"document identity could not be resolved; retry with document_id from the retrieval result"}
	}
	args["document_id"] = trusted.documentID
	args["dataset_id"] = trusted.datasetID
	delete(args, "document_name")
	if trusted.documentName != "" {
		args["document_name"] = trusted.documentName
	}
	return json.Marshal(args)
}

func (r *RetrievalTool) validateRequestScopeBinding(ctx context.Context, args retrievalArgs) error {
	if !runtime.RequestScopeFromContext(ctx).HasFilters() {
		return nil
	}
	// Tool bindings persisted without retrieval_from mean dataset retrieval
	// whenever dataset_ids/kb_ids are configured (same fallback as arg
	// normalization); only an explicit non-dataset mode is unsupported.
	defaultsFrom := r.defaults.RetrievalFrom
	if defaultsFrom == "" && len(compactStrings(r.defaults.DatasetIDs)) > 0 {
		defaultsFrom = "dataset"
	}
	if args.RetrievalFrom != "dataset" || defaultsFrom != "dataset" {
		return fmt.Errorf("explicit request scope supports configured dataset retrieval only")
	}
	configured := compactStrings(r.defaults.DatasetIDs)
	requested := compactStrings(args.DatasetIDs)
	if len(configured) == 0 {
		return fmt.Errorf("explicit request scope requires fixed configured datasets")
	}
	allowed := make(map[string]bool, len(configured))
	for _, id := range configured {
		if strings.Contains(id, "@") {
			return fmt.Errorf("explicit request scope requires fixed configured datasets")
		}
		allowed[id] = true
	}
	if len(requested) != len(configured) {
		return fmt.Errorf("tool arguments cannot change request-scoped dataset bindings")
	}
	for _, id := range requested {
		if !allowed[id] {
			return fmt.Errorf("tool arguments cannot change request-scoped dataset bindings")
		}
	}
	return nil
}
