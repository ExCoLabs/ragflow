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

package elasticsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"ragflow/internal/utility"

	"github.com/elastic/go-elasticsearch/v8/esapi"
)

// docMetaIndexPattern matches every tenant's doc metadata index.
const docMetaIndexPattern = "ragflow_doc_meta_*"

// SyncDocMetaDynamicTemplates puts the dynamic templates of
// doc_meta_es_mapping.json on the doc metadata indices that already exist.
// The index template shapes only indices created after it; without this, a
// metadata key first written to an older index gets ES's default string
// mapping, whose keyword subfield drops values over 256 characters, so a
// filter on such a value (a long source path) silently matches nothing.
// Keys already mapped keep their mapping.
func (e *Engine) SyncDocMetaDynamicTemplates(ctx context.Context) error {
	return e.putDocMetaDynamicTemplates(ctx, []string{docMetaIndexPattern})
}

func (e *Engine) putDocMetaDynamicTemplates(ctx context.Context, indices []string) error {
	mappingPath, err := utility.FindConfFileInProject("doc_meta_es_mapping.json")
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*mappingPath)
	if err != nil {
		return fmt.Errorf("failed to read mapping file %q: %w", *mappingPath, err)
	}
	var file struct {
		Mappings struct {
			DynamicTemplates []json.RawMessage `json:"dynamic_templates"`
		} `json:"mappings"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("failed to parse mapping file %q: %w", *mappingPath, err)
	}
	if len(file.Mappings.DynamicTemplates) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"dynamic_templates": file.Mappings.DynamicTemplates})
	if err != nil {
		return err
	}
	allowNoIndices := true
	res, err := esapi.IndicesPutMappingRequest{
		Index:          indices,
		Body:           bytes.NewReader(body),
		AllowNoIndices: &allowNoIndices,
	}.Do(ctx, e.client)
	defer closeESBody(res)
	if err != nil {
		return fmt.Errorf("failed to update doc metadata dynamic templates: %w", err)
	}
	if res.IsError() {
		bodyBytes, _ := io.ReadAll(res.Body)
		return fmt.Errorf("elasticsearch returned error updating doc metadata dynamic templates: %s, body: %s", res.Status(), string(bodyBytes))
	}
	return nil
}
