//go:build integration

package elasticsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v8"
	"github.com/elastic/go-elasticsearch/v8/esapi"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"ragflow/internal/entity"
	"ragflow/internal/utility"
)

// A doc metadata index created before the dynamic template (as every tenant's
// index on a running cluster was) gets it from the start-up sync: a new string
// key then keeps keyword values over 256 characters, so contains finds a long
// path, while keys mapped before keep their mapping. Works on its own
// throwaway index only.
func TestDocMetaDynamicTemplatesOnExistingIndex(t *testing.T) {
	if os.Getenv("ES_HOST") == "" {
		t.Skip("set ES_HOST (and ES_USERNAME / ES_PASSWORD) to run against a real cluster")
	}
	client, err := elasticsearch.NewClient(elasticsearch.Config{
		Addresses: []string{os.Getenv("ES_HOST")},
		Username:  os.Getenv("ES_USERNAME"), Password: os.Getenv("ES_PASSWORD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{client: client}
	ctx := t.Context()
	tenant := fmt.Sprintf("zzpr100test%d", time.Now().UnixNano())
	index := buildMetadataIndexName(tenant)
	do := func(req esapi.Request) map[string]any {
		t.Helper()
		res, err := req.Do(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.IsError() {
			t.Fatalf("%s: %s", res.Status(), raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	// The index as created before this change: the mapping file without its dynamic templates.
	mappingPath, err := utility.FindConfFileInProject("doc_meta_es_mapping.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(*mappingPath)
	if err != nil {
		t.Fatal(err)
	}
	var mapping map[string]any
	if err := json.Unmarshal(raw, &mapping); err != nil {
		t.Fatal(err)
	}
	delete(mapping["mappings"].(map[string]any), "dynamic_templates")
	oldMapping, _ := json.Marshal(mapping)
	do(esapi.IndicesCreateRequest{Index: index, Body: bytes.NewReader(oldMapping)})
	t.Cleanup(func() {
		res, err := esapi.IndicesDeleteRequest{Index: []string{index}}.Do(context.Background(), client)
		if err == nil {
			res.Body.Close()
		}
	})
	put := func(id string, meta map[string]any) {
		body, _ := json.Marshal(map[string]any{"id": id, "kb_id": "kb-test", "meta_fields": meta})
		do(esapi.IndexRequest{Index: index, DocumentID: id, Body: bytes.NewReader(body), Refresh: "true"})
	}
	long := "2018_055 nst/" + strings.Repeat("podklady k vykresom/", 20) + "statika/rp/a101 vystuz stropnej dosky.pdf"
	if len(long) <= 256 {
		t.Fatalf("test path is %d characters, want over 256", len(long))
	}
	// Mapped before the template: the default keyword drops the long value.
	put("doc-old", map[string]any{"root": "2018_055 nst", "old_path": long})

	if err := eng.putDocMetaDynamicTemplates(ctx, []string{index}); err != nil {
		t.Fatal(err)
	}

	put("doc-long", map[string]any{"path_search": long, "path": long})
	put("doc-short", map[string]any{"path_search": "2018_055 nst/03 sp/architektura/a.pdf"})

	got := do(esapi.IndicesGetMappingRequest{Index: []string{index}})
	props := got[index].(map[string]any)["mappings"].(map[string]any)["properties"].(map[string]any)["meta_fields"].(map[string]any)["properties"].(map[string]any)
	ignoreAbove := func(key string) float64 {
		kw := props[key].(map[string]any)["fields"].(map[string]any)["keyword"].(map[string]any)
		v, _ := kw["ignore_above"].(float64)
		return v
	}
	if ignoreAbove("root") != 256 || ignoreAbove("path_search") != 8191 {
		t.Fatalf("ignore_above root=%v path_search=%v, want 256 (kept) and 8191", ignoreAbove("root"), ignoreAbove("path_search"))
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&entity.Knowledgebase{}); err != nil {
		t.Fatal(err)
	}
	status := string(entity.StatusValid)
	if err := db.Create(&entity.Knowledgebase{ID: "kb-test", TenantID: tenant, Status: &status}).Error; err != nil {
		t.Fatal(err)
	}
	contains := []map[string]interface{}{{"key": "path_search", "op": "contains", "value": "Statika/RP"}}
	if ids := eng.FilterDocIdsByMetaPushdown(ctx, db, []string{"kb-test"}, contains, "and"); len(ids) != 1 || ids[0] != "doc-long" {
		t.Fatalf("contains on a %d-character path = %v, want [doc-long]", len(long), ids)
	}
	before := []map[string]interface{}{{"key": "old_path", "op": "contains", "value": "statika/rp"}}
	if ids := eng.FilterDocIdsByMetaPushdown(ctx, db, []string{"kb-test"}, before, "and"); len(ids) != 0 {
		t.Fatalf("control: contains on a default-mapped long value = %v, want no match", ids)
	}
	exact := []map[string]interface{}{{"key": "path", "op": "in", "value": []interface{}{long}}}
	if ids := eng.FilterDocIdsByMetaPushdown(ctx, db, []string{"kb-test"}, exact, "and"); len(ids) != 1 || ids[0] != "doc-long" {
		t.Fatalf("exact path = %v, want [doc-long]", ids)
	}
}
