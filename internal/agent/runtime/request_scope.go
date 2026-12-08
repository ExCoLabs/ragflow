package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

type scopeCondition struct {
	Key   string   `json:"key"`
	Op    string   `json:"op"`
	Value []string `json:"value"`
}

// filterCondition is the condition as a manual meta_data_filter entry: "in"
// takes the value list, "contains" its one substring.
func (c scopeCondition) filterCondition() map[string]any {
	if c.Op == "contains" {
		return map[string]any{"key": c.Key, "op": c.Op, "value": c.Value[0]}
	}
	values := make([]any, len(c.Value))
	for i, value := range c.Value {
		values[i] = value
	}
	return map[string]any{"key": c.Key, "op": c.Op, "value": values}
}

type RequestScope struct {
	datasets   []string
	conditions []scopeCondition
	// relax lists condition keys the request itself allows the server to
	// drop, cumulatively and in order, when scoped retrieval comes back
	// sparse. Keys not listed here stay hard ceilings.
	relax []string
}

type requestScopeKey struct{}

var scopeMetadataKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var scopeDatasetID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ParseRequestScope(raw json.RawMessage) (*RequestScope, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > 16384 {
		return nil, fmt.Errorf("meta_data_filter exceeds 16 KiB")
	}
	var input struct {
		Method     string            `json:"method"`
		Logic      string            `json:"logic"`
		DatasetIDs []string          `json:"dataset_ids"`
		Manual     *[]scopeCondition `json:"manual"`
		Relax      []string          `json:"relax"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, fmt.Errorf("invalid meta_data_filter: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("meta_data_filter must be one object")
	}
	if input.Method != "manual" || input.Manual == nil {
		return nil, fmt.Errorf("meta_data_filter requires method=manual and a manual list")
	}
	if input.Logic != "" && input.Logic != "and" {
		return nil, fmt.Errorf("meta_data_filter.logic must be and")
	}
	if len(input.DatasetIDs) > 32 || len(*input.Manual) > 32 {
		return nil, fmt.Errorf("meta_data_filter allows at most 32 datasets and conditions")
	}
	scope := &RequestScope{}
	seen := make(map[string]bool)
	for _, id := range input.DatasetIDs {
		if !scopeDatasetID.MatchString(id) {
			return nil, fmt.Errorf("invalid meta_data_filter dataset id")
		}
		if !seen[id] {
			scope.datasets = append(scope.datasets, id)
			seen[id] = true
		}
	}
	for _, condition := range *input.Manual {
		if !scopeMetadataKey.MatchString(condition.Key) || len(condition.Value) == 0 {
			return nil, fmt.Errorf("meta_data_filter conditions require a metadata key and a value")
		}
		switch {
		case condition.Op == "in" && len(condition.Value) <= 256:
		case condition.Op == "contains" && len(condition.Value) == 1:
		default:
			return nil, fmt.Errorf("meta_data_filter conditions require op=in with 1..256 values or op=contains with one value")
		}
		for _, value := range condition.Value {
			if strings.TrimSpace(value) == "" || len(value) > 512 || strings.ContainsRune(value, 0) {
				return nil, fmt.Errorf("invalid meta_data_filter condition value")
			}
		}
		scope.conditions = append(scope.conditions, condition)
	}
	if scope.HasFilters() && len(scope.datasets) == 0 {
		return nil, fmt.Errorf("agent meta_data_filter requires dataset_ids to distinguish project and methodology tools")
	}
	declared := make(map[string]bool, len(scope.conditions))
	for _, condition := range scope.conditions {
		declared[condition.Key] = true
	}
	seenRelax := make(map[string]bool, len(input.Relax))
	for _, key := range input.Relax {
		if !scopeMetadataKey.MatchString(key) || !declared[key] {
			return nil, fmt.Errorf("meta_data_filter relax must name declared condition keys")
		}
		if seenRelax[key] {
			return nil, fmt.Errorf("meta_data_filter relax lists %q twice", key)
		}
		seenRelax[key] = true
		scope.relax = append(scope.relax, key)
	}
	return scope, nil
}

func WithRequestScope(ctx context.Context, scope *RequestScope) context.Context {
	return context.WithValue(ctx, requestScopeKey{}, scope)
}

func RequestScopeFromContext(ctx context.Context) *RequestScope {
	scope, _ := ctx.Value(requestScopeKey{}).(*RequestScope)
	return scope
}

func (s *RequestScope) HasFilters() bool {
	return s != nil && len(s.conditions) > 0
}

func (s *RequestScope) DatasetIDs() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.datasets...)
}

// RelaxLevels returns how many scope levels the request permits beyond the
// strict filter: level 0 is the full filter, level n drops the first n relax
// keys. A caller iterates levels 0..RelaxLevels() inclusive.
func (s *RequestScope) RelaxLevels() int {
	if s == nil {
		return 0
	}
	return len(s.relax)
}

func (s *RequestScope) filterWithDropped(dropped int) map[string]any {
	omit := make(map[string]bool, dropped)
	for i := 0; i < dropped && i < len(s.relax); i++ {
		omit[s.relax[i]] = true
	}
	conditions := make([]any, 0, len(s.conditions))
	for _, condition := range s.conditions {
		if omit[condition.Key] {
			continue
		}
		conditions = append(conditions, condition.filterCondition())
	}
	if len(conditions) == 0 {
		return nil
	}
	return map[string]any{"method": "manual", "logic": "and", "manual": conditions}
}

// FilterAtLevel returns the request filter for relaxation level n: the full
// filter minus the first n declared-relaxable conditions. Nil means no
// metadata conditions remain — only dataset bindings still gate the request.
func (s *RequestScope) FilterAtLevel(level int) map[string]any {
	if s == nil {
		return nil
	}
	return s.filterWithDropped(level)
}

// DroppedKeys reports which declared-relaxable condition keys a given level
// removes, for diagnostics.
func (s *RequestScope) DroppedKeys(level int) []string {
	if s == nil || level <= 0 {
		return nil
	}
	if level > len(s.relax) {
		level = len(s.relax)
	}
	return append([]string(nil), s.relax[:level]...)
}

// RelaxableKeys returns the declared-relaxable condition keys in drop order.
func (s *RequestScope) RelaxableKeys() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.relax...)
}

// FilterDropping returns the filter with exactly the given keys removed —
// the model-facing counterpart of FilterAtLevel. Only declared-relaxable keys
// may drop; the second return value reports which of the requested keys were
// actually dropped, so undeclared keys surface as no-ops in diagnostics.
func (s *RequestScope) FilterDropping(keys []string) (map[string]any, []string) {
	if s == nil {
		return nil, nil
	}
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	declared := make(map[string]bool, len(s.relax))
	for _, k := range s.relax {
		declared[k] = true
	}
	conditions := make([]any, 0, len(s.conditions))
	dropped := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, condition := range s.conditions {
		if want[condition.Key] && declared[condition.Key] {
			if !seen[condition.Key] {
				seen[condition.Key] = true
				dropped = append(dropped, condition.Key)
			}
			continue
		}
		conditions = append(conditions, condition.filterCondition())
	}
	var filter map[string]any
	if len(conditions) > 0 {
		filter = map[string]any{"method": "manual", "logic": "and", "manual": conditions}
	}
	return filter, dropped
}

// FloorFilter is the narrowest filter the request can ever reach — every
// declared-relaxable condition dropped. Document-tool authorization checks
// against it so hard keys (e.g. project_id) still bound what a relaxed
// retrieval may hand out.
func (s *RequestScope) FloorFilter() map[string]any {
	if s == nil {
		return nil
	}
	return s.filterWithDropped(len(s.relax))
}

func (s *RequestScope) Filter() map[string]any {
	if s == nil {
		return nil
	}
	conditions := make([]any, 0, len(s.conditions))
	for _, condition := range s.conditions {
		conditions = append(conditions, condition.filterCondition())
	}
	return map[string]any{"method": "manual", "logic": "and", "manual": conditions}
}

// HeaderValue is the scope's hard bounds (dataset ids and every condition no
// relax level drops) as unpadded base64url JSON, for MCP header templates
// (${sys_request_scope}): servers outside RAGflow's filters, e.g. one reading
// a file share, enforce it themselves. "" without filters.
func (s *RequestScope) HeaderValue() string {
	if !s.HasFilters() {
		return ""
	}
	manual := []any{}
	if floor := s.FloorFilter(); floor != nil {
		manual = floor["manual"].([]any)
	}
	raw, err := json.Marshal(map[string]any{"dataset_ids": s.datasets, "manual": manual})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (s *RequestScope) Fingerprint() string {
	if !s.HasFilters() {
		return ""
	}
	datasets := s.DatasetIDs()
	slices.Sort(datasets)
	conditions := make([]string, 0, len(s.conditions))
	for _, condition := range s.conditions {
		values := slices.Clone(condition.Value)
		slices.Sort(values)
		condition.Value = slices.Compact(values)
		raw, _ := json.Marshal(condition)
		conditions = append(conditions, string(raw))
	}
	slices.Sort(conditions)
	relax := append([]string(nil), s.relax...)
	raw, _ := json.Marshal(map[string]any{"version": 1, "datasets": datasets, "conditions": slices.Compact(conditions), "relax": relax})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (s *RequestScope) AppliesTo(datasetIDs []string) (bool, error) {
	if !s.HasFilters() {
		return false, nil
	}
	selected := make(map[string]bool, len(s.datasets))
	for _, id := range s.datasets {
		selected[id] = true
	}
	inside, outside := false, false
	for _, id := range datasetIDs {
		if selected[id] {
			inside = true
		} else {
			outside = true
		}
	}
	if inside && outside {
		return false, fmt.Errorf("filtered retrieval cannot mix scoped and unscoped datasets")
	}
	return inside, nil
}
