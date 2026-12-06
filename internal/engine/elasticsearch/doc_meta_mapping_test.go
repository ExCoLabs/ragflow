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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Existing doc metadata indices get the mapping file's dynamic templates, so a
// new string key is indexed with the long keyword limit, not ES's 256.
func TestSyncDocMetaDynamicTemplates(t *testing.T) {
	var gotPath, gotMethod string
	var body struct {
		DynamicTemplates []map[string]struct {
			PathMatch string `json:"path_match"`
			Mapping   struct {
				Fields struct {
					Keyword struct {
						IgnoreAbove int `json:"ignore_above"`
					} `json:"keyword"`
				} `json:"fields"`
			} `json:"mapping"`
		} `json:"dynamic_templates"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		gotPath, gotMethod = r.URL.Path, r.Method
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("body %s: %v", raw, err)
		}
		_, _ = w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer srv.Close()

	if err := newTestEngine(t, srv.URL).SyncDocMetaDynamicTemplates(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut || gotPath != "/ragflow_doc_meta_*/_mapping" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if len(body.DynamicTemplates) != 1 {
		t.Fatalf("dynamic templates = %+v", body.DynamicTemplates)
	}
	tpl := body.DynamicTemplates[0]["meta_strings"]
	if tpl.PathMatch != "meta_fields.*" || tpl.Mapping.Fields.Keyword.IgnoreAbove != 8191 {
		t.Fatalf("meta_strings = %+v", tpl)
	}
}

func TestSyncDocMetaDynamicTemplatesReportsRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"reason":"nope"}}`))
	}))
	defer srv.Close()
	if err := newTestEngine(t, srv.URL).SyncDocMetaDynamicTemplates(t.Context()); err == nil {
		t.Fatal("a refused mapping update was reported as success")
	}
}
