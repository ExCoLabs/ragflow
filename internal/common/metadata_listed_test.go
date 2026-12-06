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

package common

import (
	"reflect"
	"testing"
)

func TestUnlistedMetadataKeys(t *testing.T) {
	fields := DeclaredMetadataFieldsFromParserConfig(map[string]any{"metadata": map[string]any{"metadata": []any{
		map[string]any{"key": "path", "type": "string", "listed": false},
		map[string]any{"key": "path_search", "type": "string", "listed": false},
		map[string]any{"key": "phase", "type": "string", "listed": true},
		map[string]any{"key": "project", "type": "string"},
	}}})
	if got := UnlistedMetadataKeys(fields); !reflect.DeepEqual(got, []string{"path", "path_search"}) {
		t.Fatalf("unlisted = %v", got)
	}
}
