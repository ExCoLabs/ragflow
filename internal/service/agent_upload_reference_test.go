package service

import (
	"encoding/json"
	"reflect"
	"testing"

	"ragflow/internal/agent/canvas"
)

func TestBeginUploadReferenceComesFromTheStoredDSL(t *testing.T) {
	var c canvas.Canvas
	dsl := `{"components": {"begin": {"obj": {"component_name": "Begin", "params": {
		"mode": "conversational", "upload_reference": " Upload:\\{name} ", "upload_reference_extensions": ["pdf", ".XLSX"]}}}}}`
	if err := json.Unmarshal([]byte(dsl), &c); err != nil {
		t.Fatal(err)
	}
	reference, extensions := beginUploadReference(&c)
	if reference != `Upload:\{name}` || !reflect.DeepEqual(extensions, []string{"pdf", "xlsx"}) {
		t.Fatalf("got %q, %v", reference, extensions)
	}
	if reference, _ := beginUploadReference(&canvas.Canvas{}); reference != "" {
		t.Fatalf("no Begin: got %q", reference)
	}
}
