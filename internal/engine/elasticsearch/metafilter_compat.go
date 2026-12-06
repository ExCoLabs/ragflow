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
//  WITHOUT WARRANTIES OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package elasticsearch

import (
	"ragflow/internal/engine/internal/esoscommon"
	"ragflow/internal/engine/metafilter"
)

// The chunk-level metadata code (chunk_meta.go, meta_facets.go, meta_values.go)
// predates the move of the shared filter DSL into metafilter/esoscommon.

type UnsupportedMetaFilterError = metafilter.UnsupportedMetaFilterError

var (
	dateRegex = metafilter.DateRegex
	rangeOps  = metafilter.RangeOps
)

func coerceRangeValue(value interface{}, flt map[string]interface{}) interface{} {
	return metafilter.CoerceRangeValue(value, flt)
}

func coerceString(value interface{}, flt map[string]interface{}) string {
	return metafilter.CoerceString(value, flt)
}

func escapeWildcard(text string) string {
	return metafilter.EscapeWildcard(text)
}

func buildMetadataIndexName(tenantID string) string {
	return esoscommon.BuildMetadataIndexName(tenantID)
}
