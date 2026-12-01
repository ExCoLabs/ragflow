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

package nlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"ragflow/internal/common"
)

func TestRetrievalEmitsMetadataMetric(t *testing.T) {
	for _, tt := range []struct {
		name    string
		req     RetrievalRequest
		outcome string
	}{
		{name: "empty", outcome: "empty"},
		{name: "validation error", req: RetrievalRequest{Question: "PRIVATE_QUESTION", TenantIDs: []string{"PRIVATE_TENANT"}, KbIDs: []string{"PRIVATE_DATASET"}, Page: 2, PageSize: 10, RerankCandidatesCount: new(1)}, outcome: "error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := os.CreateTemp(t.TempDir(), "metric")
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			oldStdout, oldLogger := os.Stdout, common.Logger
			os.Stdout, common.Logger = output, nil
			defer func() { os.Stdout, common.Logger = oldStdout, oldLogger }()
			svc := NewRetrievalService(nil, nil)
			_, callErr := svc.Retrieval(common.WithSessionID(t.Context(), "PRIVATE_SESSION"), &tt.req)
			if (callErr != nil) != (tt.outcome == "error") {
				t.Fatalf("unexpected retrieval error: %v", callErr)
			}
			if _, err := output.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			var metric map[string]any
			decoder := json.NewDecoder(output)
			if err := decoder.Decode(&metric); err != nil {
				t.Fatalf("missing metric: %v", err)
			}
			if len(metric) != 4 || metric["event"] != "retrieval_metric" || metric["outcome"] != tt.outcome || metric["result_count"] != float64(0) {
				t.Fatalf("unexpected metric fields: %v", metric)
			}
			if duration, ok := metric["duration_s"].(float64); !ok || duration < 0 {
				t.Fatalf("invalid duration: %v", metric["duration_s"])
			}
			var extra any
			if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				t.Fatalf("extra metric data: %v", err)
			}
		})
	}
}

func TestRetrievalMetricOutcomesAndPrivacy(t *testing.T) {
	for _, tt := range []struct {
		name    string
		result  *RetrievalResult
		err     error
		outcome string
		count   int
	}{
		{name: "success", result: &RetrievalResult{Chunks: []map[string]interface{}{{"content": "PRIVATE_CONTENT", "doc_id": "PRIVATE_DOCUMENT"}}}, outcome: "success", count: 1},
		{name: "empty", result: &RetrievalResult{}, outcome: "empty"},
		{name: "error", err: errors.New("PRIVATE_ERROR token=PRIVATE_TOKEN"), outcome: "error"},
		{name: "cancelled", err: fmt.Errorf("PRIVATE_CANCEL: %w", context.Canceled), outcome: "cancelled"},
		{name: "timeout", err: fmt.Errorf("PRIVATE_TIMEOUT: %w", context.DeadlineExceeded), outcome: "timeout"},
		{name: "panic or missing result", outcome: "error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			writeRetrievalMetric(&output, time.Now().Add(-time.Second), tt.result, tt.err)
			if strings.Contains(output.String(), "PRIVATE_") {
				t.Fatal("sensitive data leaked into metric")
			}
			var metric map[string]any
			if err := json.Unmarshal(output.Bytes(), &metric); err != nil {
				t.Fatal(err)
			}
			if len(metric) != 4 || metric["event"] != "retrieval_metric" || metric["outcome"] != tt.outcome || metric["result_count"] != float64(tt.count) || metric["duration_s"].(float64) < 1 {
				t.Fatalf("unexpected metric: %v", metric)
			}
		})
	}
}

func TestRetrievalTimings(t *testing.T) {
	// No accumulator on the context: every recording site is a no-op.
	var none *RetrievalTimings
	none.add(embedPhase, time.Now())
	if embed, search, rerank := none.Snapshot(); embed+search+rerank != 0 {
		t.Fatalf("nil timings = %v %v %v", embed, search, rerank)
	}
	if retrievalTimingsFrom(t.Context()) != nil {
		t.Fatal("a bare context carries timings")
	}

	timings := &RetrievalTimings{}
	if retrievalTimingsFrom(WithRetrievalTimings(t.Context(), timings)) != timings {
		t.Fatal("timings not read back from the context")
	}
	// The candidate search embeds the query first, so its 50 ms contain the
	// embedding's 20 ms; a second attempt adds to both.
	now := time.Now()
	for range 2 {
		timings.add(embedPhase, now.Add(-20*time.Millisecond))
		timings.add(searchPhase, now.Add(-50*time.Millisecond))
		timings.add(rerankPhase, now.Add(-10*time.Millisecond))
	}
	embed, search, rerank := timings.Snapshot()
	if embed < 40*time.Millisecond || rerank < 20*time.Millisecond {
		t.Fatalf("embed=%v rerank=%v, want at least 40ms and 20ms", embed, rerank)
	}
	// 100 ms of candidate search minus the embedding inside it; never the sum.
	if search < 50*time.Millisecond || search >= 100*time.Millisecond {
		t.Fatalf("search=%v, want the embedding taken out of ~100ms", search)
	}
}
