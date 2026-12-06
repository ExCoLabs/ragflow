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
	"context"
	"errors"
	"slices"
	"testing"

	"ragflow/internal/common"
	modelModule "ragflow/internal/entity/models"
)

// testKBIDs stands for the searched datasets in tests that serve the metadata
// index from a fixture (useMetaIndex).
var testKBIDs = []string{"kb-test"}

// useMetaIndex serves the doc metadata index and its value space from meta for
// the rest of the test, as the engine would answer them.
func useMetaIndex(t *testing.T, meta common.MetaData) {
	t.Helper()
	useMetaIndexDocs(t, meta)
	origSpace := metaValueSpaceLoader
	metaValueSpaceLoader = func(context.Context, []string) (common.MetaValueSpace, error) {
		return meta.ValueSpace(), nil
	}
	t.Cleanup(func() { metaValueSpaceLoader = origSpace })
}

// useMetaIndexDocs is useMetaIndex for the document filter alone, for tests
// that stub the value space themselves.
func useMetaIndexDocs(t *testing.T, meta common.MetaData) {
	t.Helper()
	orig := metaPushdownResolver
	metaPushdownResolver = func(_ context.Context, _ []string, conditions []map[string]interface{}, logic string) []string {
		input := &common.MetaFilterInput{Logic: logic}
		for _, c := range conditions {
			op, _ := c["op"].(string)
			key, _ := c["key"].(string)
			input.Conditions = append(input.Conditions, common.MetaCondition{Operator: op, Key: key, Value: c["value"]})
		}
		ids := common.MetaFilter(meta, input)
		if ids == nil {
			ids = []string{}
		}
		return ids
	}
	t.Cleanup(func() { metaPushdownResolver = orig })
}

func mustApplyMetaDataFilter(t *testing.T, ctx context.Context, filter map[string]interface{}, question string, model *modelModule.ChatModel, base, kbIDs []string, resolver ...ManualValueResolver) []string {
	t.Helper()
	ids, err := ApplyMetaDataFilter(ctx, filter, question, testChatRef(model), base, kbIDs, resolver...)
	if err != nil {
		t.Fatalf("ApplyMetaDataFilter: %v", err)
	}
	return ids
}

func mustApplyMetaDataFilterWithDiagnostics(t *testing.T, ctx context.Context, filter map[string]interface{}, question string, model *modelModule.ChatModel, base, kbIDs []string, diagnostics *common.MetadataFilterDiagnostic, resolver ...ManualValueResolver) []string {
	t.Helper()
	ids, err := ApplyMetaDataFilterWithDiagnostics(ctx, filter, question, testChatRef(model), base, kbIDs, diagnostics, resolver...)
	if err != nil {
		t.Fatalf("ApplyMetaDataFilterWithDiagnostics: %v", err)
	}
	return ids
}

func mustApplyMetaDataScope(t *testing.T, ctx context.Context, filter map[string]interface{}, question string, model *modelModule.ChatModel, base, kbIDs []string, chunkMeta *common.ChunkMetadataConfig, resolver ...ManualValueResolver) *MetaScope {
	t.Helper()
	scope, err := ApplyMetaDataScope(ctx, filter, question, testChatRef(model), base, kbIDs, chunkMeta, resolver...)
	if err != nil {
		t.Fatalf("ApplyMetaDataScope: %v", err)
	}
	return scope
}

func mustApplyMetaDataScopeWithDiagnostics(t *testing.T, ctx context.Context, filter map[string]interface{}, question string, model *modelModule.ChatModel, base, kbIDs []string, chunkMeta *common.ChunkMetadataConfig, diagnostics *common.MetadataFilterDiagnostic, resolver ...ManualValueResolver) *MetaScope {
	t.Helper()
	scope, err := ApplyMetaDataScopeWithDiagnostics(ctx, filter, question, testChatRef(model), base, kbIDs, chunkMeta, diagnostics, resolver...)
	if err != nil {
		t.Fatalf("ApplyMetaDataScopeWithDiagnostics: %v", err)
	}
	return scope
}

// Operator aliases the filter APIs accept reach the index in canonical form,
// and their negative forms are refused like the canonical ones.
func TestResolveMetaFilterDocIDsNormalisesOperators(t *testing.T) {
	var seen []string
	orig := metaPushdownResolver
	metaPushdownResolver = func(_ context.Context, _ []string, conditions []map[string]interface{}, _ string) []string {
		for _, c := range conditions {
			seen = append(seen, c["op"].(string))
		}
		return []string{}
	}
	t.Cleanup(func() { metaPushdownResolver = orig })

	conditions := []map[string]interface{}{
		{"key": "n", "op": "is", "value": "5"},
		{"key": "n", "op": ">=", "value": "1"},
		{"key": "n", "op": " == ", "value": "x"},
	}
	if _, err := ResolveMetaFilterDocIDs(t.Context(), testKBIDs, conditions, "and"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"=", "≥", "in"}; !slices.Equal(seen, want) {
		t.Fatalf("pushed ops %v, want %v", seen, want)
	}
	for _, op := range []string{"!=", "not is", "not in"} {
		_, err := ResolveMetaFilterDocIDs(t.Context(), testKBIDs, []map[string]interface{}{{"key": "n", "op": op, "value": "x"}}, "and")
		if !errors.Is(err, ErrMetaFilterUnresolved) {
			t.Errorf("op %q: err = %v, want ErrMetaFilterUnresolved", op, err)
		}
	}
}

// testChatRef wraps a test model the way callers without a group reference do;
// nil stays nil so "no model" keeps its meaning.
func testChatRef(model *modelModule.ChatModel) *ChatModelRef {
	if model == nil {
		return nil
	}
	return &ChatModelRef{Model: model}
}
