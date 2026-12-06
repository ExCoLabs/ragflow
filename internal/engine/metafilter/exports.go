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

package metafilter

// Exported for the chunk-level metadata filters (elasticsearch/chunk_meta.go),
// so they coerce and escape values exactly like the doc-level translator.

// DateRegex matches a bare YYYY-MM-DD date value.
var DateRegex = dateRegex

// RangeOps maps a comparison operator to its ES range key.
var RangeOps = rangeOps

// CoerceRangeValue coerces a range bound the way the doc-level translator does.
func CoerceRangeValue(value interface{}, flt map[string]interface{}) interface{} {
	return coerceRangeValue(value, flt)
}

// CoerceString renders a filter value as the string a keyword clause compares.
func CoerceString(value interface{}, flt map[string]interface{}) string {
	return coerceString(value, flt)
}

// EscapeWildcard escapes ES wildcard metacharacters in text.
func EscapeWildcard(text string) string {
	return escapeWildcard(text)
}
