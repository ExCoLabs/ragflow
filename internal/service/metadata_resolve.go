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
	"fmt"
	"regexp"
	"strings"

	"ragflow/internal/common"
	"ragflow/internal/dao"
	"ragflow/internal/engine"
)

// ErrMetaFilterUnresolved is returned for a metadata filter the doc metadata
// index cannot answer exactly. There is no in-memory fallback: the flattened
// metadata scan stops at the doc store's result window (10,000 documents), so
// evaluating a filter over it answers for an arbitrary subset of the corpus.
var ErrMetaFilterUnresolved = errors.New("metadata filter cannot be resolved on the metadata index")

// metaPushdownResolver answers a filter on the doc metadata index; nil means it
// could not (see engine.DocEngine.FilterDocIdsByMetaPushdown). A package-level
// var so tests can stand in for the engine.
var metaPushdownResolver = func(ctx context.Context, kbIDs []string, conditions []map[string]interface{}, logic string) []string {
	docEngine := engine.Get()
	if docEngine == nil {
		return nil
	}
	return docEngine.FilterDocIdsByMetaPushdown(ctx, dao.DB, kbIDs, conditions, logic)
}

// ResolveMetaFilterDocIDs returns every document of kbIDs that matches
// conditions, read from the doc metadata index without a result cap. An empty
// slice is a definitive "no match".
func ResolveMetaFilterDocIDs(ctx context.Context, kbIDs []string, conditions []map[string]interface{}, logic string) ([]string, error) {
	prepared, err := prepareMetaConditions(kbIDs, conditions)
	if err != nil {
		return nil, err
	}
	ids := metaPushdownResolver(ctx, kbIDs, prepared, logic)
	if ids == nil {
		return nil, ErrMetaFilterUnresolved
	}
	return ids, nil
}

// prepareMetaConditions rejects what the doc metadata index cannot answer and
// reshapes the rest for it (pushdownCondition).
func prepareMetaConditions(kbIDs []string, conditions []map[string]interface{}) ([]map[string]interface{}, error) {
	if len(kbIDs) == 0 || len(conditions) == 0 {
		return nil, fmt.Errorf("%w: no datasets or no conditions", ErrMetaFilterUnresolved)
	}
	prepared := make([]map[string]interface{}, len(conditions))
	for i, c := range conditions {
		op, _ := c["op"].(string)
		c = map[string]interface{}{"key": c["key"], "op": common.NormalizeOperator(strings.TrimSpace(op)), "value": c["value"]}
		if op, _ := c["op"].(string); multiValueNegativeOps[op] {
			// A document holding several values matches "≠ a" through its other
			// values, so the index cannot answer it the way the operator reads.
			return nil, fmt.Errorf("%w: operator %q is not supported; list the wanted values with \"in\"", ErrMetaFilterUnresolved, op)
		}
		prepared[i] = pushdownCondition(c)
	}
	return prepared, nil
}

// pushdownCondition reshapes one condition so the ES translation keeps its
// values as strings: "=" lowercases a text value in Go and then relies on ES
// case_insensitive, which folds ASCII only ("Š" never matches), and a []string
// "in" value is encoded as a nested array ES rejects. A one-value "in" matches
// the same documents through the keyword field. A numeric-looking "=" keeps
// its operator, which compares it as a number.
func pushdownCondition(condition map[string]interface{}) map[string]interface{} {
	op, _ := condition["op"].(string)
	value := condition["value"]
	if text, ok := value.(string); ok && op == "=" && !isNumeric(text) {
		op, value = "in", []interface{}{text}
	}
	if list, ok := value.([]string); ok {
		values := make([]interface{}, len(list))
		for i, item := range list {
			values[i] = item
		}
		value = values
	}
	return map[string]interface{}{"key": condition["key"], "op": op, "value": value}
}

// plainNumber is a number as written in metadata. Not strconv.ParseFloat: it
// accepts "2018_055" (digit separators), a project code.
var plainNumber = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

func isNumeric(text string) bool {
	return plainNumber.MatchString(strings.TrimSpace(text))
}

var multiValueNegativeOps = map[string]bool{"≠": true, "not in": true}

func resolveMetaConditions(ctx context.Context, kbIDs []string, conditions []MetaFilterCondition, logic string) ([]string, error) {
	return ResolveMetaFilterDocIDs(ctx, kbIDs, metaConditionMaps(conditions), logic)
}
