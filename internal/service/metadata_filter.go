//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"ragflow/internal/common"
	"ragflow/internal/dao"
	"ragflow/internal/engine"
	"ragflow/internal/engine/types"
	"ragflow/internal/entity"
	"ragflow/internal/rag/prompts"
	"ragflow/internal/tokenizer"
	"regexp"

	"strconv"
	"strings"
	"time"

	"github.com/kaptinlin/jsonrepair"

	"go.uber.org/zap"

	modelModule "ragflow/internal/entity/models"
)

var extraNewlinesRe = regexp.MustCompile(`\n{3,}`)

// MetaFilterCondition represents a single filter condition
type MetaFilterCondition struct {
	Key   string      `json:"key"`
	Value interface{} `json:"value"`
	Op    string      `json:"op"`
	// Strength is "hard" (a requirement: filter) or "soft" (a preference:
	// boost). The model only emits it when asked (MetaFilterPromptOptions.AllowSoft).
	Strength string `json:"strength,omitempty"`
}

// MetaFilterPromptOptions are the optional parts of the meta_filter.md prompt.
type MetaFilterPromptOptions struct {
	// AllowSoft asks the model to tag each condition "hard" or "soft", so one
	// call serves both the metadata filter and the metadata boost.
	AllowSoft bool
	// Instructions is free-text guidance set on the chat, agent or search
	// (meta_data_filter.instructions): which value fits which kind of
	// question, when not to filter. Unlike anything stored on the dataset it
	// is per consumer, so two chats over one dataset can filter differently.
	Instructions string
}

// MetaFilterInstructionsLimit caps meta_data_filter.instructions in the
// prompt. The form bounds the field, but a config written through the API is
// not, and this prompt carries no token budgeting.
const MetaFilterInstructionsLimit = 4000

// MetaFilterInstructions reads meta_data_filter.instructions, trimmed and
// capped at MetaFilterInstructionsLimit characters.
func MetaFilterInstructions(metaDataFilter map[string]interface{}) string {
	text, _ := metaDataFilter["instructions"].(string)
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > MetaFilterInstructionsLimit {
		text = string(runes[:MetaFilterInstructionsLimit]) + "…"
	}
	return text
}

// MetaFilterResult represents the result of LLM-generated filter
type MetaFilterResult struct {
	Conditions []MetaFilterCondition `json:"conditions"`
	Logic      string                `json:"logic"`
}

// compareValues compares two metadata values for relational operators
// (>, <, >=, <=). It attempts numeric comparison first so that
// lexicographic ordering like "10" < "2" or "100" < "20" no longer
// produces wrong results for years, prices, counts, etc. If either
// operand is not a valid number, it falls back to lexicographic string
// comparison so non-numeric metadata (names, tags, etc.) still works.
func compareValues(val1, val2, op string) bool {
	if f1, err1 := strconv.ParseFloat(val1, 64); err1 == nil {
		if f2, err2 := strconv.ParseFloat(val2, 64); err2 == nil {
			switch op {
			case ">":
				return f1 > f2
			case "<":
				return f1 < f2
			case ">=":
				return f1 >= f2
			case "<=":
				return f1 <= f2
			}
		}
	}
	switch op {
	case ">":
		return val1 > val2
	case "<":
		return val1 < val2
	case ">=":
		return val1 >= val2
	case "<=":
		return val1 <= val2
	}
	return false
}

// ManualValueResolver is a callback function to transform manual filter values
type ManualValueResolver func(map[string]interface{}) map[string]interface{}

// NoMatchDocIDSentinel forces retrieval to return no documents when filters match nothing.
const NoMatchDocIDSentinel = "-999"

// metaFilterIfBlock matches one {% if name %}...{% endif %} block of
// meta_filter.md. Blocks do not nest within the same name; a block nested in
// another (allow_soft inside instructions) is resolved first.
func metaFilterIfBlock(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)\{%\s*if\s+` + regexp.QuoteMeta(name) + `\s*%\}(.*?)\{%\s*endif\s*%\}`)
}

// metaFilterTemplateBlocks lists the conditional blocks of meta_filter.md,
// inner blocks first: allow_soft also appears inline inside the instructions
// block, and a non-greedy match of the outer block would otherwise stop at the
// inner {% endif %}.
var metaFilterTemplateBlocks = []struct {
	name string
	re   *regexp.Regexp
}{
	{"allow_soft", metaFilterIfBlock("allow_soft")},
	{"constraints", metaFilterIfBlock("constraints")},
	{"metadata_descriptions", metaFilterIfBlock("metadata_descriptions")},
	{"instructions", metaFilterIfBlock("instructions")},
}

// renderTemplateIf keeps (unwraps) or drops every block re matches.
//
// A tag that starts its line also takes the newline after it, so a block
// written on lines of its own leaves no stray blank line (Jinja's
// trim_blocks); an inline tag ("operators{% if allow_soft %} and
// strength{% endif %}.") takes nothing, so the surrounding text keeps its
// line breaks.
func renderTemplateIf(tmpl string, re *regexp.Regexp, keep bool) string {
	atLineStart := func(i int) bool { return i == 0 || tmpl[i-1] == '\n' }
	skipNewline := func(i int) int {
		if i < len(tmpl) && tmpl[i] == '\n' {
			return i + 1
		}
		return i
	}
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringSubmatchIndex(tmpl, -1) {
		start, end, bodyStart, bodyEnd := m[0], m[1], m[2], m[3]
		if atLineStart(start) {
			bodyStart = skipNewline(bodyStart)
		}
		if atLineStart(bodyEnd) {
			end = skipNewline(end)
		}
		b.WriteString(tmpl[last:start])
		if keep && bodyStart <= bodyEnd {
			b.WriteString(tmpl[bodyStart:bodyEnd])
		}
		last = end
	}
	b.WriteString(tmpl[last:])
	return b.String()
}

// renderMetaFilterTemplate renders the Jinja2-like template from meta_filter.md
func renderMetaFilterTemplate(currentDate, metadataKeys, question, constraints, descriptions string, opts MetaFilterPromptOptions) (string, error) {
	templateContent, err := (prompts.EmbeddedPromptLoader{}).Load("meta_filter")
	if err != nil {
		return "", err
	}

	// Resolve the conditional blocks before substituting any value, so text
	// coming from the question, a dataset owner's description or the
	// consumer's instructions is never parsed as template syntax.
	keep := map[string]bool{
		"allow_soft":            opts.AllowSoft,
		"constraints":           constraints != "",
		"metadata_descriptions": descriptions != "",
		"instructions":          opts.Instructions != "",
	}
	result := templateContent
	for _, block := range metaFilterTemplateBlocks {
		result = renderTemplateIf(result, block.re, keep[block.name])
	}
	// Clean up any extra newlines from removed blocks, before the values go
	// in so a value's own blank lines survive.
	result = extraNewlinesRe.ReplaceAllString(result, "\n\n")

	// A single pass: a substituted value is not scanned for further placeholders.
	result = strings.NewReplacer(
		"{{ current_date }}", currentDate,
		"{{ metadata_keys }}", metadataKeys,
		"{{ user_question }}", question,
		"{{ constraints }}", constraints,
		"{{ metadata_descriptions }}", descriptions,
		"{{ instructions }}", opts.Instructions,
	).Replace(result)

	return strings.TrimSpace(result), nil
}

// genMetaFilterPrompt builds the prompt for LLM-based metadata filter generation
func genMetaFilterPrompt(metaDataJSON, question, constraintsJSON, descriptionsJSON, currentDate string, opts MetaFilterPromptOptions) string {
	prompt, err := renderMetaFilterTemplate(currentDate, metaDataJSON, question, constraintsJSON, descriptionsJSON, opts)
	if err != nil {
		common.Warn("Failed to render meta filter template, using fallback", zap.Error(err))
		// Fallback to empty prompt
		return ""
	}
	return prompt
}

// metaFilterDescriptionLimit caps the characters of a single metadata key
// description that reach the meta_filter prompt.
const metaFilterDescriptionLimit = 1024

// offeredMetaKeyDescriptions renders the key descriptions for the prompt, as a
// JSON object, or "" when none apply.
//
// Only the keys actually offered are kept: a semi_auto call narrows the key
// set deliberately, and a description for a key the model cannot filter on is
// noise it may act upon. HTML escaping is off so a description reaches the
// model as written, not with "&" turned into "\u0026".
func offeredMetaKeyDescriptions(offeredKeys map[string][]string, descriptions map[string]string) string {
	offered := make(map[string]string, len(descriptions))
	for key, description := range descriptions {
		if _, ok := offeredKeys[key]; !ok || strings.TrimSpace(description) == "" {
			continue
		}
		// A description is a legend for a value space, but the dataset config
		// accepts 65535 characters per key. Cap it: this prompt carries no
		// token budgeting, and a description long enough to crowd out the
		// value space, the question or the answer costs the filter entirely.
		if runes := []rune(description); len(runes) > metaFilterDescriptionLimit {
			description = string(runes[:metaFilterDescriptionLimit]) + "…"
		}
		offered[key] = description
	}
	if len(offered) == 0 {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(offered); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

// GenMetaFilter generates filter conditions using LLM based on the metadata
// value space and the question.
//
// valueSpace carries no document IDs on purpose: the generator only ever shows
// the model the distinct values, and building that space from an aggregation
// rather than from a document scan is what makes it complete.
//
// descriptions optionally maps a metadata key to what it means, for value
// spaces whose values are codes the model cannot interpret on sight ("SP",
// "DRP"). They come from the datasets' own metadata config; see
// loadMetaKeyDescriptions.
//
// opts optionally carries the remaining prompt parts (soft conditions, the
// consumer's instructions); only the first is used.
func GenMetaFilter(ctx context.Context, chatModel *modelModule.ChatModel, valueSpace common.MetaValueSpace, question string, constraints map[string]string, descriptions map[string]string, opts ...MetaFilterPromptOptions) (*MetaFilterResult, error) {
	if chatModel == nil {
		return nil, fmt.Errorf("chat model is nil")
	}

	if len(valueSpace) == 0 {
		return &MetaFilterResult{Conditions: []MetaFilterCondition{}, Logic: "and"}, nil
	}

	metaDataJSON, _ := json.Marshal(valueSpace)
	constraintsJSON := ""
	if constraints != nil {
		constraintsBytes, _ := json.Marshal(constraints)
		constraintsJSON = string(constraintsBytes)
	}

	// Build the prompt
	currentDate := time.Now().Format("2006-01-02")
	var promptOpts MetaFilterPromptOptions
	if len(opts) > 0 {
		promptOpts = opts[0]
	}
	descriptionsJSON := offeredMetaKeyDescriptions(valueSpace, descriptions)
	systemPrompt := genMetaFilterPrompt(string(metaDataJSON), question, constraintsJSON, descriptionsJSON, currentDate, promptOpts)

	// Build user message
	userMessage := "Generate filters:"

	// The metadata block is the whole value space of the dataset, so its size is
	// set by the data rather than by anything here: one high-cardinality key can
	// push the system prompt past the model's context on its own, and that got
	// more likely -- not less -- once the value space stopped being cut short by
	// the doc store's result window. Left unchecked the result is a failed model
	// request rather than a degraded filter.
	//
	// Trimming to fit would be worse than refusing. The conditions returned here
	// are applied as a hard document scope, so a filter chosen from a value list
	// that lost entries excludes matching documents, and the model cannot report
	// that it only saw part of the metadata -- the answer looks exactly as
	// confident either way. So when the prompt does not fit, return no conditions
	// and skip the model call that could only produce an answer we must not use.
	// Empty conditions leave the search unscoped, which ApplyMetaDataFilter reads
	// as "no scope": a filter that fails to narrow is recoverable, one that
	// narrows to the wrong documents is not.
	//
	// A ContextLength of 0 means it could not be resolved; tokenizer.Fit reads
	// that as its 8192 default, never as "no budget".
	contextLength := 0
	if info := chatModel.Info(); info != nil {
		contextLength = info.ContextLength
	}
	fitted, _, _ := tokenizer.Fit([]tokenizer.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userMessage},
	}, contextLength)
	if len(fitted) != 2 || fitted[0].Content != systemPrompt {
		common.Warn("GenMetaFilter: the metadata value space does not fit the model context; returning no conditions so the search stays unscoped rather than filtered on a partial value list",
			zap.Int("context_length", contextLength),
			zap.Int("keys", len(valueSpace)))
		return &MetaFilterResult{Conditions: []MetaFilterCondition{}, Logic: "and"}, nil
	}

	// Build messages: system prompt + user message
	messages := []modelModule.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userMessage},
	}

	// Call LLM using ChatModel
	response, err := chatModel.ChatWithMessages(ctx, messages, nil, nil)
	if err != nil {
		common.Warn("ChatWithMessages failed for GenMetaFilter",
			zap.String("model",

				*chatModel.ModelName),
			zap.Error(err))
		return nil, fmt.Errorf("failed to generate meta filter: %w", err)
	}

	if response == nil || response.Answer == nil {
		return nil, fmt.Errorf("empty response from meta filter generation")
	}

	// Clean up response
	responseStr := strings.TrimSpace(*response.Answer)
	responseStr = common.StripThinkTrailing(responseStr)
	responseStr = jsonFenceRE.ReplaceAllString(responseStr, "")
	responseStr = strings.TrimSpace(responseStr)

	// Parse JSON with repair — try standard parsing first, then attempt repairs
	var result MetaFilterResult
	if err := json.Unmarshal([]byte(responseStr), &result); err != nil {
		// Attempt JSON repair for common LLM output issues
		repaired, rerr := jsonrepair.Repair(responseStr)
		if rerr != nil {
			repaired = responseStr
		}
		if err2 := json.Unmarshal([]byte(repaired), &result); err2 != nil {
			common.Warn("Failed to parse meta filter response after repair",
				zap.String("raw", responseStr[:min(len(responseStr), 200)]),
				zap.Error(err))
			return &MetaFilterResult{Conditions: []MetaFilterCondition{}, Logic: "and"}, nil
		}
	}

	common.Info("GenMetaFilter result", zap.Any("conditions", result.Conditions), zap.String("logic", result.Logic))

	return &result, nil
}

// ApplyMetaFilter applies filter conditions to metadata and returns matching doc IDs.
// It converts service-layer MetaFilterCondition to common.MetaCondition, then delegates
// all conditions and their logic to common.MetaFilter which handles multi-condition
// AND/OR merging internally. This eliminates the duplicate merge logic that previously
// existed between ApplyMetaFilter and common.MetaFilter.
func ApplyMetaFilter(metaData common.MetaData, filters []MetaFilterCondition, logic string) []string {
	if len(filters) == 0 {
		return []string{}
	}

	conditions := make([]common.MetaCondition, 0, len(filters))
	for _, f := range filters {
		conditions = append(conditions, convertToMetaCondition(f))
	}

	return common.MetaFilter(metaData, &common.MetaFilterInput{
		Conditions: conditions,
		Logic:      logic,
	})
}

// convertToMetaCondition converts a MetaFilterCondition to common.MetaCondition,
// normalizing operator symbols and value types for common.MetaFilter.
//
// Operator normalization:
//   - "==" = "="    "!=" = "≠"
//   - ">=" = "≥"    "<=" = "≤"
//   - "is" = "="    "not is" = "≠"
//     (see common.metadata_utils.operatorMapping for the full list)
//
// Value conversion:
//   - "in" / "not in": comma-separated strings become []interface{};
//     arrays are preserved only when every member is a string. Arrays with
//     non-string members become nil so the condition matches no documents.
//   - all other operators: passed through as-is.
func convertToMetaCondition(f MetaFilterCondition) common.MetaCondition {
	mc := common.MetaCondition{
		Key:      f.Key,
		Operator: common.NormalizeOperator(f.Op),
		Value:    f.Value,
	}
	switch f.Op {
	case "in", "not in":
		if values, ok := f.Value.([]interface{}); ok {
			for _, value := range values {
				if _, ok := value.(string); !ok {
					mc.Value = nil
					return mc
				}
			}
			return mc
		}
		strVal, ok := f.Value.(string)
		if !ok {
			return mc
		}
		parts := strings.Split(strVal, ",")
		arr := make([]interface{}, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				arr = append(arr, trimmed)
			}
		}
		mc.Value = arr
	}
	return mc
}

// applySingleCondition applies a single filter condition and returns matching doc IDs
func applySingleCondition(metaData map[string]interface{}, condition MetaFilterCondition) []string {
	key := condition.Key
	rawValue := condition.Value
	op := condition.Op

	// For most operators, value is a single string; only "in" / "not in" accept lists.
	strValue := fmt.Sprintf("%v", rawValue)

	valueMap, ok := metaData[key].(map[string]interface{})
	if !ok {
		return []string{}
	}

	var result []string

	switch op {
	case "=", "==":
		if docIDs, exists := valueMap[strValue]; exists {
			switch v := docIDs.(type) {
			case []interface{}:
				for _, id := range v {
					if idStr, ok := id.(string); ok {
						result = append(result, idStr)
					}
				}
			case []string:
				result = append(result, v...)
			}
		}
	case "!=", "≠":
		for val, docIDs := range valueMap {
			if strings.EqualFold(val, strValue) {
				continue
			}
			switch v := docIDs.(type) {
			case []interface{}:
				for _, id := range v {
					if idStr, ok := id.(string); ok {
						result = append(result, idStr)
					}
				}
			case []string:
				result = append(result, v...)
			}
		}
	case "contains":
		for val, docIDs := range valueMap {
			if common.ContainsFold(val, strValue) {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "not contains":
		for val, docIDs := range valueMap {
			if !common.ContainsFold(val, strValue) {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "in":
		inValues := metaFilterValues(rawValue)
		for _, v := range inValues {
			if docIDs, exists := valueMap[v]; exists {
				switch ids := docIDs.(type) {
				case []interface{}:
					for _, id := range ids {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, ids...)
				}
			}
		}
	case "not in":
		excludeValues := make(map[string]bool)
		for _, v := range metaFilterValues(rawValue) {
			excludeValues[strings.ToLower(v)] = true
		}
		for val, docIDs := range valueMap {
			if !excludeValues[strings.ToLower(val)] {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "start with":
		for val, docIDs := range valueMap {
			if strings.HasPrefix(strings.ToLower(val), strings.ToLower(strValue)) {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "end with":
		for val, docIDs := range valueMap {
			if strings.HasSuffix(strings.ToLower(val), strings.ToLower(strValue)) {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "empty":
		if len(valueMap) == 0 {
			return []string{}
		}
	case "not empty":
		if len(valueMap) > 0 {
			for _, docIDs := range valueMap {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case ">":
		for val, docIDs := range valueMap {
			if compareValues(val, strValue, ">") {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "<":
		for val, docIDs := range valueMap {
			if compareValues(val, strValue, "<") {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case ">=":
		for val, docIDs := range valueMap {
			if compareValues(val, strValue, ">=") {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	case "<=":
		for val, docIDs := range valueMap {
			if compareValues(val, strValue, "<=") {
				switch v := docIDs.(type) {
				case []interface{}:
					for _, id := range v {
						if idStr, ok := id.(string); ok {
							result = append(result, idStr)
						}
					}
				case []string:
					result = append(result, v...)
				}
			}
		}
	default:
		// Default to equality check
		if docIDs, exists := valueMap[strValue]; exists {
			switch v := docIDs.(type) {
			case []interface{}:
				for _, id := range v {
					if idStr, ok := id.(string); ok {
						result = append(result, idStr)
					}
				}
			case []string:
				result = append(result, v...)
			}
		}
	}
	return result
}

// metaFilterValues extracts string values from a MetaFilterCondition Value which can
// be a single string, a []string, or a []interface{} (used by "in" / "not in" operators).
func metaFilterValues(value interface{}) []string {
	switch v := value.(type) {
	case string:
		parts := strings.Split(v, ",")
		result := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				result = append(result, p)
			}
		}
		return result
	case []interface{}:
		result := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				s = strings.TrimSpace(s)
				if s != "" {
					result = append(result, s)
				}
			}
		}
		return result
	case []string:
		result := make([]string, 0, len(v))
		for _, s := range v {
			s = strings.TrimSpace(s)
			if s != "" {
				result = append(result, s)
			}
		}
		return result
	default:
		return []string{fmt.Sprintf("%v", v)}
	}
}

// MetadataConditionToDocIDs applies metadata_condition against pre-loaded
// metadata and returns a comma-separated doc ID string.
// Returns "-999" when conditions are non-empty but match nothing.
func MetadataConditionToDocIDs(metaData common.MetaData, metadataCondition map[string]interface{}) string {
	if metadataCondition == nil {
		return ""
	}
	input := common.ParseAndConvert(metadataCondition)
	if input == nil {
		return ""
	}
	filtered := common.MetaFilter(metaData, input)

	rawConditions, _ := metadataCondition["conditions"].([]interface{})
	if len(rawConditions) > 0 && len(filtered) == 0 {
		return "-999"
	}
	if len(filtered) == 0 {
		return ""
	}
	return strings.Join(filtered, ",")
}

// metaValueSpaceLoader reads the metadata value space the filter generator is
// shown. A package-level var so tests can drive the incomplete-read path
// without a configured doc engine.
var metaValueSpaceLoader = func(ctx context.Context, kbIDs []string) (common.MetaValueSpace, error) {
	return NewMetadataService().GetMetaValueSpaceByKBs(ctx, kbIDs)
}

// loadMetaKeyDescriptions returns what each metadata key means, as declared in
// the datasets' own metadata config (parser_config.metadata, edited at
// /datasets/<id>/metadata/config). The parse-time extractor already reads it;
// the filter generator needs it too, or a value space made of codes leaves it
// nothing to map the wording of a question onto.
//
// Best effort, and only called for the LLM-driven methods, so manual filters
// never pay for the dataset reads. A dataset without a config contributes
// nothing, and the first non-empty description for a key wins when several
// datasets are searched together. A variable so tests can stub the database.
var loadMetaKeyDescriptions = func(ctx context.Context, kbIDs []string) map[string]string {
	if len(kbIDs) == 0 || dao.DB == nil {
		return nil
	}
	fields, err := NewMetadataService().DeclaredMetadataFields(ctx, kbIDs)
	if err != nil {
		common.Warn("Metadata key descriptions could not be read", zap.Strings("kb_ids", kbIDs), zap.Error(err))
		return nil
	}
	return metaKeyDescriptions(fields)
}

// metaKeyDescriptions folds declared metadata fields into {key: description},
// the first non-empty description for a key winning.
func metaKeyDescriptions(fields []common.MetadataFieldDef) map[string]string {
	out := make(map[string]string, len(fields))
	for _, field := range fields {
		description := strings.TrimSpace(field.Description)
		if description == "" {
			continue
		}
		if _, seen := out[field.Key]; !seen {
			out[field.Key] = description
		}
	}
	return out
}

// genMetaFilterWithFailover runs the GenMetaFilter LLM call under the shared
// gp- group failover: a member failure flips that member inactive and retries
// on the next member. A nil chatRef (or one that resolves to no model)
// surfaces the same error a nil GenMetaFilter model does, so the caller's
// degrade path — keep the caller's own document scope — is unchanged.
func genMetaFilterWithFailover(ctx context.Context, chatRef *ChatModelRef, valueSpace common.MetaValueSpace, question string, constraints map[string]string, descriptions map[string]string, opts ...MetaFilterPromptOptions) (*MetaFilterResult, error) {
	var filters *MetaFilterResult
	err := chatRef.Invoke(ctx, func(ctx context.Context, chatModel *modelModule.ChatModel) error {
		result, gerr := GenMetaFilter(ctx, chatModel, valueSpace, question, constraints, descriptions, opts...)
		filters = result
		return gerr
	})
	return filters, err
}

// ApplyMetaDataFilter applies metadata filtering rules and returns the document
// scope retrieval must be constrained to.
// Supports three modes:
// - auto: generate filter conditions via LLM
// - semi_auto: generate conditions using selected metadata keys only via LLM
// - manual: directly filter based on provided conditions
//
// When kbIDs is supplied, metadata filters are pushed down to the doc metadata
// index (ES/Infinity) via FilterDocIdsByMetaPushdown instead of being evaluated
// in-memory. The in-memory meta_filter path remains the fallback.
//
// The return value carries three distinct outcomes:
//
//   - nil -- no metadata narrowing. The filter produced no
//     conditions, or was refused because the value space could not be shown to
//     the model in full. Callers keep their own document scope and search it
//     unfiltered; a filter that fails to narrow is recoverable, one that narrows
//     to the wrong documents is not.
//   - []string{NoMatchDocIDSentinel} -- manual conditions, or an opted-in
//     generated-filter relaxation, that match no document. Callers must not
//     turn this empty selection into an unfiltered search.
//   - any other slice -- the documents the filter selected.
//
// nil must never be turned into the sentinel: that would answer "the metadata
// was unusable" with "no documents exist", which is the one outcome the user
// did not ask for.
func ApplyMetaDataFilter(
	ctx context.Context,
	metaDataFilter map[string]interface{},
	metaData common.MetaData,
	question string,
	chatRef *ChatModelRef,
	baseDocIDs []string,
	kbIDs []string,
	manualValueResolver ...ManualValueResolver,
) []string {
	return ApplyMetaDataFilterWithDiagnostics(
		ctx, metaDataFilter, metaData, question, chatRef, baseDocIDs, kbIDs, nil, manualValueResolver...,
	)
}

// ApplyMetaDataFilterWithDiagnostics is ApplyMetaDataFilter that also records
// what the filter resolved to in diagnostics when diagnostics is non-nil. For
// auto/semi_auto the conditions are the LLM's, which a caller has no other
// way to see. Filtering behaviour, including the three-state return value,
// is identical to ApplyMetaDataFilter.
func ApplyMetaDataFilterWithDiagnostics(
	ctx context.Context,
	metaDataFilter map[string]interface{},
	metaData common.MetaData,
	question string,
	chatRef *ChatModelRef,
	baseDocIDs []string,
	kbIDs []string,
	diagnostics *common.MetadataFilterDiagnostic,
	manualValueResolver ...ManualValueResolver,
) []string {
	method, _ := metaDataFilter["method"].(string)
	if method == "" {
		method = "disabled"
	}
	record := metaFilterRecorder(diagnostics, method)

	if metaDataFilter == nil {
		record("disabled", nil, "", 0)
		return baseDocIDs
	}

	// What the model is shown. Deliberately not metaData: that is built by
	// GetFlattedMetaByKBs, which reads the doc-meta index with a fixed size cap
	// and so stops at the doc store's result window -- past it the model is
	// handed the metadata of an arbitrary prefix and asked to pick a value that
	// may not be in it. It then either picks a wrong value (search scoped to the
	// wrong documents) or picks nothing (filter dropped, whole-corpus search);
	// neither failure surfaces. An aggregation sees every document regardless of
	// the window, and the generator only ever needs the values -- the document
	// IDs stay in metaData for the in-memory filter, the only caller that needs
	// them.
	//
	// ok=false means the value space could not be read in full, which is not the
	// same as empty: any filter generated from what did arrive could exclude
	// matching documents, so the caller skips filtering rather than substituting
	// the result-window limited scan, which is incomplete in the same way.
	var (
		valueSpace     common.MetaValueSpace
		valueSpaceRead bool
		valueSpaceOK   bool
	)
	getValueSpace := func() (common.MetaValueSpace, bool) {
		if !valueSpaceRead {
			valueSpaceRead = true
			valueSpace, valueSpaceOK = resolveMetaValueSpace(ctx, kbIDs, metaData)
		}
		return valueSpace, valueSpaceOK
	}

	// Helper to run metadata filter with push-down fallback
	// runMetadataFilter executes filter conditions via push-down (ES/Infinity)
	// when possible, falling back to in-memory filtering when push-down is not
	// viable or fails.
	//
	// The nil-vs-empty-slice convention (matching Python):
	//   nil        -> push-down was not viable / errored -> fall back to in-memory
	//   []string{} -> push-down succeeded but found 0 matching docs -> definitive,
	//                 do NOT fall back to in-memory (empty result is authoritative)
	runMetadataFilter := func(conditions []MetaFilterCondition, logic string) []string {
		// Try ES/Infinity push-down first
		if len(conditions) > 0 && len(kbIDs) > 0 {
			docEngine := engine.Get()
			if docEngine != nil {
				// Convert []MetaFilterCondition to []map[string]interface{}
				condMaps := make([]map[string]interface{}, len(conditions))
				for i, c := range conditions {
					condMaps[i] = map[string]interface{}{
						"key":   c.Key,
						"op":    c.Op,
						"value": c.Value,
					}
				}
				pushdownIDs := docEngine.FilterDocIdsByMetaPushdown(ctx, dao.DB, kbIDs, condMaps, logic)
				// nil  = push-down not viable / errored -> fall back to in-memory
				// non-nil (including empty slice) = push-down definitive -> use as-is
				if pushdownIDs != nil {
					return pushdownIDs
				}
			}
		}
		// Fall back to in-memory filter
		return ApplyMetaFilter(metaData, conditions, logic)
	}

	switch method {
	case "auto":
		space, ok := getValueSpace()
		if !ok {
			record("not_generated", nil, "", 0)
			return nil
		}
		filters, err := genMetaFilterWithFailover(ctx, chatRef, space, question, nil, loadMetaKeyDescriptions(ctx, kbIDs), MetaFilterPromptOptions{Instructions: MetaFilterInstructions(metaDataFilter)})
		if err != nil {
			common.Warn("Failed to generate meta filter", zap.Error(err))
			record("not_generated", nil, "", 0)
			return baseDocIDs
		}
		return generatedMetadataDocIDs(metaDataFilter, filters, baseDocIDs, runMetadataFilter, record, diagnostics)

	case "semi_auto":
		selectedKeys := []string{}
		constraints := make(map[string]string)

		if semiAuto, ok := metaDataFilter["semi_auto"].([]interface{}); ok {
			for _, item := range semiAuto {
				switch v := item.(type) {
				case string:
					selectedKeys = append(selectedKeys, v)
				case map[string]interface{}:
					if key, ok := v["key"].(string); ok {
						selectedKeys = append(selectedKeys, key)
						if op, ok := v["op"].(string); ok {
							constraints[key] = op
						}
					}
				}
			}
		}

		if len(selectedKeys) > 0 {
			space, ok := getValueSpace()
			if !ok {
				record("not_generated", nil, "", 0)
				return nil
			}
			// Filter the value space to only selected keys
			filteredSpace := make(common.MetaValueSpace)
			for _, key := range selectedKeys {
				if val, exists := space[key]; exists {
					filteredSpace[key] = val
				}
			}

			if len(filteredSpace) > 0 {
				filters, err := genMetaFilterWithFailover(ctx, chatRef, filteredSpace, question, constraints, loadMetaKeyDescriptions(ctx, kbIDs), MetaFilterPromptOptions{Instructions: MetaFilterInstructions(metaDataFilter)})
				if err != nil {
					common.Warn("Failed to generate meta filter", zap.Error(err))
					record("not_generated", nil, "", 0)
					return baseDocIDs
				}
				return generatedMetadataDocIDs(metaDataFilter, filters, baseDocIDs, runMetadataFilter, record, diagnostics)
			}
		}
		// None of the selected keys exist in the metadata, so there was
		// nothing to ask the LLM about.
		record("not_generated", nil, "", 0)
		return baseDocIDs

	case "manual":
		manualFilters, _ := metaDataFilter["manual"].([]interface{})
		logic := "and"
		if logicVal, ok := metaDataFilter["logic"].(string); ok {
			logic = logicVal
		}
		if len(manualFilters) == 0 {
			record("not_generated", nil, logic, 0)
			return baseDocIDs
		}

		// Apply manual_value_resolver callback if provided
		if len(manualValueResolver) > 0 && manualValueResolver[0] != nil {
			resolver := manualValueResolver[0]
			resolvedFilters := make([]interface{}, 0, len(manualFilters))
			for _, item := range manualFilters {
				if cond, ok := item.(map[string]interface{}); ok {
					resolvedFilters = append(resolvedFilters, resolver(cond))
				}
			}
			manualFilters = resolvedFilters
		}

		conditions := make([]MetaFilterCondition, 0, len(manualFilters))
		for _, item := range manualFilters {
			if cond, ok := item.(map[string]interface{}); ok {
				condition := MetaFilterCondition{}
				if key, ok := cond["key"].(string); ok {
					condition.Key = key
				}
				if value, exists := cond["value"]; exists {
					condition.Value = value
				}
				if op, ok := cond["op"].(string); ok {
					condition.Op = common.NormalizeOperator(op)
				}
				conditions = append(conditions, condition)
			}
		}

		filteredIDs := runMetadataFilter(conditions, logic)
		docIDs := constrainDocIDs(baseDocIDs, filteredIDs)
		if len(manualFilters) > 0 && len(docIDs) == 0 {
			// The user named these conditions, so no match is the answer.
			record("no_matches", conditions, logic, 0)
			return []string{NoMatchDocIDSentinel}
		}
		record("applied", conditions, logic, len(docIDs))
		return docIDs

	case "disabled":
		record("disabled", nil, "", 0)
		return baseDocIDs
	}

	record("unsupported", nil, "", 0)
	return baseDocIDs
}

// resolveMetaValueSpace reads the value space the filter generator is shown:
// the aggregation over kbIDs, or the values of metaData when there are no
// kbIDs or the aggregation failed outright. ok=false means the aggregation
// came back incomplete, and no filter may be generated from it.
func resolveMetaValueSpace(ctx context.Context, kbIDs []string, metaData common.MetaData) (common.MetaValueSpace, bool) {
	var valueSpace common.MetaValueSpace
	if len(kbIDs) > 0 {
		space, err := metaValueSpaceLoader(ctx, kbIDs)
		switch {
		case errors.Is(err, types.ErrMetaValueSpaceIncomplete):
			common.Warn("Metadata value space came back incomplete; skipping metadata filtering",
				zap.Strings("kb_ids", kbIDs), zap.Error(err))
			return nil, false
		case err != nil:
			common.Warn("Metadata value-space lookup failed; falling back to the flattened scan", zap.Error(err))
		default:
			valueSpace = space
		}
	}
	if len(valueSpace) == 0 {
		valueSpace = metaData.ValueSpace()
	}
	return valueSpace, true
}

// metaFilterRecorder returns the function that records a metadata filter
// outcome into diagnostics (a no-op when diagnostics is nil). It is the one
// recording path behind every diagnostic: retrieval test (meta_filter on the
// response), chat and agent references (metadata_filters).
func metaFilterRecorder(diagnostics *common.MetadataFilterDiagnostic, method string) func(status string, conditions []MetaFilterCondition, logic string, matched int) {
	return func(status string, conditions []MetaFilterCondition, logic string, matched int) {
		if diagnostics == nil {
			return
		}
		if logic == "" {
			logic = "and"
		}
		*diagnostics = common.MetadataFilterDiagnostic{
			Method:               method,
			Status:               status,
			Conditions:           metaConditionMaps(conditions),
			Logic:                logic,
			MatchedDocumentCount: matched,
		}
	}
}

func generatedRelaxationKeys(config map[string]interface{}) map[string]bool {
	keys := make(map[string]bool)
	switch values := config["relax_generated_keys"].(type) {
	case []interface{}:
		for _, value := range values {
			if key, ok := value.(string); ok && (key == "phase" || key == "flow") {
				keys[key] = true
			}
		}
	case []string:
		for _, key := range values {
			if key == "phase" || key == "flow" {
				keys[key] = true
			}
		}
	}
	return keys
}

func generatedMetadataDocIDs(config map[string]interface{}, filters *MetaFilterResult, baseDocIDs []string, run func([]MetaFilterCondition, string) []string, record func(string, []MetaFilterCondition, string, int), diagnostic *common.MetadataFilterDiagnostic) []string {
	docIDs := constrainDocIDs(baseDocIDs, run(filters.Conditions, filters.Logic))
	recordGenerated(record, filters, len(docIDs))
	if len(docIDs) > 0 {
		return docIDs
	}
	keys := generatedRelaxationKeys(config)
	if len(keys) == 0 || len(filters.Conditions) == 0 {
		return nil
	}
	kept := make([]MetaFilterCondition, 0, len(filters.Conditions))
	hasProject := false
	for _, condition := range filters.Conditions {
		if condition.Key == "project" || condition.Key == "project_id" {
			value, ok := condition.Value.(string)
			if ok && strings.TrimSpace(value) != "" && (condition.Op == "=" || condition.Op == "contains") {
				hasProject = true
			}
		}
		if !keys[condition.Key] {
			kept = append(kept, condition)
		}
	}
	if !hasProject || (filters.Logic != "" && filters.Logic != "and") || len(kept) == len(filters.Conditions) {
		if diagnostic != nil {
			diagnostic.RelaxationStatus = "skipped_unsafe_or_unchanged"
		}
		return []string{NoMatchDocIDSentinel}
	}
	docIDs = constrainDocIDs(baseDocIDs, run(kept, filters.Logic))
	recordGenerated(record, &MetaFilterResult{Conditions: kept, Logic: filters.Logic}, len(docIDs))
	if diagnostic != nil {
		diagnostic.OriginalConditions = metaConditionMaps(filters.Conditions)
		diagnostic.RelaxationAttempted = true
		diagnostic.RelaxationStatus = "no_matches"
		if len(docIDs) > 0 {
			diagnostic.RelaxationStatus = "applied"
		}
	}
	if len(docIDs) == 0 {
		return []string{NoMatchDocIDSentinel}
	}
	return docIDs
}

// recordGenerated records the outcome of an LLM-generated (auto/semi_auto)
// filter whose conditions narrowed the search to matched documents.
func recordGenerated(record func(string, []MetaFilterCondition, string, int), filters *MetaFilterResult, matched int) {
	switch {
	case len(filters.Conditions) == 0:
		record("not_generated", nil, filters.Logic, 0)
	case matched == 0:
		record("no_matches", filters.Conditions, filters.Logic, 0)
	default:
		record("applied", filters.Conditions, filters.Logic, matched)
	}
}

// chatMetadataScope is shared by standard retrieval and the agent's corpus
// tools. It applies the chat's meta_data_filter to docIDs and returns
// the document scope (docIDs unchanged when the filter does not narrow it) and,
// when chunkMeta is active on every dataset, the filter and boost to run on the
// metadata stored on chunks.
func (s *ChatPipelineService) chatMetadataScope(ctx context.Context, chat *entity.Chat, question string, model *modelModule.ChatModel, docIDs, kbIDs []string, chunkMeta *common.ChunkMetadataConfig) ([]string, *common.ChunkMetaScope) {
	if chat.MetaDataFilter == nil || len(*chat.MetaDataFilter) == 0 || len(kbIDs) == 0 || question == "" {
		return docIDs, nil
	}
	var meta common.MetaData
	var err error
	if s.MetadataSvc != nil {
		meta, err = s.MetadataSvc.GetFlattedMetaByKBs(ctx, kbIDs)
	}
	if err != nil {
		common.Warn("loadMetaData failed; skipping meta_data_filter", zap.Error(err))
		return docIDs, nil
	}
	chatRef := &ChatModelRef{TenantID: chat.TenantID, Ref: strings.TrimSpace(chat.LLMID), Model: model}
	scope := ApplyMetaDataScope(ctx, *chat.MetaDataFilter, meta, question, chatRef, docIDs, kbIDs, chunkMeta)
	// nil means no metadata narrowing: keep the caller's scope.
	if scope.DocIDs != nil {
		common.Debug("meta_data_filter applied", zap.Int("filtered_count", len(scope.DocIDs)), zap.Int("pre_filter_count", len(docIDs)))
		return scope.DocIDs, scope.ChunkMeta
	}
	return docIDs, scope.ChunkMeta
}

// ConstrainDocIDs keeps the filtered documents that are also in baseDocIDs, in
// base order; an empty base constrains nothing.
func ConstrainDocIDs(baseDocIDs, filteredDocIDs []string) []string {
	return constrainDocIDs(baseDocIDs, filteredDocIDs)
}

func constrainDocIDs(baseDocIDs, filteredDocIDs []string) []string {
	filteredDocIDs = common.Deduplicate(filteredDocIDs)
	if len(baseDocIDs) == 0 {
		return filteredDocIDs
	}
	if len(filteredDocIDs) == 0 {
		return []string{}
	}

	filteredSet := make(map[string]struct{}, len(filteredDocIDs))
	for _, docID := range filteredDocIDs {
		filteredSet[docID] = struct{}{}
	}
	result := make([]string, 0, min(len(baseDocIDs), len(filteredSet)))
	seen := make(map[string]struct{}, len(baseDocIDs))
	for _, docID := range baseDocIDs {
		if _, allowed := filteredSet[docID]; !allowed {
			continue
		}
		if _, exists := seen[docID]; exists {
			continue
		}
		seen[docID] = struct{}{}
		result = append(result, docID)
	}
	return result
}
