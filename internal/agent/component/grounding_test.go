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

// Citation-grounding tests. The Agent's post-stream grounding
// call reads chunks from state.Retrieval and makes a second LLM
// call to insert [ID:N] tags. The tests inject canned agentRunner
// + ChatInvoker to verify the call shape and the resulting
// outputs["content"] / outputs["grounding_status"].

package component

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"
	"gorm.io/gorm"

	"ragflow/internal/agent/canvas"
	"ragflow/internal/agent/component/prompts"
	"ragflow/internal/agent/runtime"
)

// groundingTestInvoker records the chat request and returns a
// canned response. The LLM call shape (system + user messages)
// is the only thing the grounding path cares about, so we record
// the request verbatim and return a fixed string.
type groundingTestInvoker struct {
	mu              sync.Mutex
	lastReq         ChatInvokeRequest
	responses       []string
	calls           int
	failAt          int
	cancelAfterCall context.CancelFunc
}

type groundingStreamingInvoker struct {
	groundingTestInvoker
	streamCalls int
}

func (g *groundingStreamingInvoker) Stream(ctx context.Context, db *gorm.DB, req ChatInvokeRequest, onDelta func(string, bool) error) (*ChatInvokeResponse, error) {
	g.streamCalls++
	resp, err := g.Invoke(ctx, db, req)
	if err != nil {
		return nil, err
	}
	mid := len(resp.Content) / 2
	for _, delta := range []string{resp.Content[:mid], resp.Content[mid:]} {
		if err := onDelta(delta, false); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// groundingPartialFailureInvoker streams a visible grounding delta and
// then returns an error, modelling a mid-stream grounding failure.
type groundingPartialFailureInvoker struct{}

func (groundingPartialFailureInvoker) Stream(_ context.Context, _ *gorm.DB, _ ChatInvokeRequest, onDelta func(string, bool) error) (*ChatInvokeResponse, error) {
	_ = onDelta("partial ", false)
	return nil, errors.New("grounding disconnected")
}

func (groundingPartialFailureInvoker) Invoke(_ context.Context, _ *gorm.DB, _ ChatInvokeRequest) (*ChatInvokeResponse, error) {
	return nil, errors.New("grounding disconnected")
}

func (g *groundingTestInvoker) Invoke(_ context.Context, _ *gorm.DB, req ChatInvokeRequest) (*ChatInvokeResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastReq = req
	g.calls++
	if g.cancelAfterCall != nil {
		defer g.cancelAfterCall()
	}
	if g.failAt == g.calls {
		return nil, errors.New("grounding provider failed")
	}
	if len(g.responses) == 0 {
		return &ChatInvokeResponse{Content: `{"citations":[]}`}, nil
	}
	idx := g.calls - 1
	if idx >= len(g.responses) {
		idx = len(g.responses) - 1
	}
	return &ChatInvokeResponse{Content: g.responses[idx]}, nil
}

// TestGrounding_Applied: Cite=true + state has chunks → second
// LLM call is made and the grounded content replaces the original.
func TestGroundingInsertionProposalPreservesTypography(t *testing.T) {
	inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{`{"citations":[{"anchor_id":"a1","id":"0"}]}`}}}
	previous := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	t.Cleanup(func() { SetDefaultChatInvoker(previous) })
	withAgentRunner(t, func(context.Context, AgentParam) (*schema.Message, error) {
		return schema.AssistantMessage("Text zadávateľa“.", nil), nil
	})
	state := canvas.NewCanvasState("run", "session")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "Source"}})
	var emitted []string
	ctx := runtime.WithAgentMessageEmitter(runtime.WithState(t.Context(), state), func(content, _ string) {
		if content != "" {
			emitted = append(emitted, content)
		}
	})
	out, err := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true}).Invoke(ctx, nil, map[string]any{"user_prompt": "question"})
	want := "Text zadávateľa [ID:0]“."
	if err != nil || out["content"] != want || out["grounding_status"] != "applied" || len(emitted) != 1 || emitted[0] != want {
		t.Fatalf("out=%v err=%v emitted=%q", out, err, emitted)
	}
}

func TestGroundingServerAnchorSelection(t *testing.T) {
	batch := []prompts.CitationSource{{ID: "0", Content: "Supporting source"}}
	for _, tc := range []struct{ name, answer, proposal, want, reason string }{
		{"markdown", "Residency: **100 %**.", `{"citations":[{"anchor_id":"a1","id":"0"}]}`, "Residency: **100 % [ID:0]**.", ""},
		{"typography", "Brief says „ready“.", `{"citations":[{"anchor_id":"a1","id":"0"}]}`, "Brief says „ready [ID:0]“.", ""},
		{"table_row", "| Type | Area |\n|---|---|\n| 2kk | 35–42 m² (max. 47 m²) |", `{"citations":[{"anchor_id":"a1","id":"0"}]}`, "| Type | Area |\n|---|---|\n| 2kk | 35–42 m² (max. 47 m²) [ID:0] |", ""},
		{"second_sentence", "First claim. Second claim.", `{"citations":[{"anchor_id":"a2","id":"0"}]}`, "First claim. Second claim [ID:0].", ""},
		{"unknown_anchor", "First claim.", `{"citations":[{"anchor_id":"missing","id":"0"}]}`, "First claim.", "unknown_anchor"},
		{"unknown_anchor_atomic", "First claim.", `{"citations":[{"anchor_id":"a1","id":"0"},{"anchor_id":"missing","id":"0"}]}`, "First claim.", "unknown_anchor"},
		{"legacy_quote_rejected", "First claim.", `{"citations":[{"answer_quote":"First claim","id":"0"}]}`, "First claim.", "invalid_proposal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := &groundingTestInvoker{responses: []string{tc.proposal}}
			previous := getDefaultChatInvoker()
			SetDefaultChatInvoker(inv)
			t.Cleanup(func() { SetDefaultChatInvoker(previous) })
			got, _, err := citationGroundingCall(t.Context(), nil, AgentParam{ModelID: "stub"}, tc.answer, batch)
			if got != tc.want {
				t.Errorf("got=%q want=%q err=%v", got, tc.want, err)
			}
			if tc.reason != "" {
				var rejected *citationGroundingRejectionError
				if !errors.As(err, &rejected) || rejected.reason != tc.reason {
					t.Fatalf("err=%v want=%s", err, tc.reason)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(inv.lastReq.Messages[1].Content, "<answer_anchors>") {
				t.Error("server anchor catalogue missing from request")
			}
		})
	}
}

func TestCitationAnchorCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		want         int
	}{
		{"sentences", "First claim. Second claim.", 2},
		{"bold", "Residency: **100 %**.", 1},
		{"quotation", "Brief says „ready“.", 1},
		{"table", "| Type | Area |\n|---|---|\n| Small | 32 m² |\n| Large | **68 m²** |", 2},
		{"list", "1. First claim.\n2. Second claim.", 2},
		{"unicode", "中文。 Žltý text. 👩‍💻 and 🇸🇰.", 3},
		{"existing", "First [ID:0]. Second 【ID:1】.", 2},
		{"repeated", "Repeated. Repeated.", 0},
		{"code", "```go\nvalue := 1\n```", 0},
		{"inline_code", "`value`", 0},
		{"only_marker", "[ID:0]", 0},
		{"heading", "# Heading", 0},
		{"invalid_utf8", string([]byte{0xff}), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			anchors := buildCitationAnchors(tc.answer)
			if len(anchors) != tc.want {
				t.Fatalf("anchors=%+v want=%d", anchors, tc.want)
			}
			batch := []prompts.CitationSource{{ID: "new", Content: "Supporting source"}}
			for i, anchor := range anchors {
				if anchor.ID != fmt.Sprintf("a%d", i+1) || strings.Count(tc.answer, anchor.Text) != 1 || len(anchor.Text) > citationMaxAnchorBytes {
					t.Fatalf("invalid anchor: %+v", anchor)
				}
				proposal, _ := json.Marshal(map[string]any{"citations": []map[string]string{{"anchor_id": anchor.ID, "id": "new"}}})
				out, _, err := applyCitationInsertions(tc.answer, string(proposal), batch, anchors)
				if err != nil {
					t.Fatalf("offered anchor rejected: %+v err=%v", anchor, err)
				}
				validation := validateCitationGrounding(tc.answer, out, batch, map[string]bool{"new": true, "0": true, "1": true})
				if validation.Reason != "" || validation.AddedCitations != 1 {
					t.Fatalf("offered anchor failed final guard: %+v", validation)
				}
			}
		})
	}
}

func TestCitationAnchorCatalogLimits(t *testing.T) {
	for _, long := range []bool{false, true} {
		var answer strings.Builder
		for i := 0; i < citationMaxAnchors*2; i++ {
			if long {
				answer.WriteString(strings.Repeat("Žltý detail ", 90))
			}
			fmt.Fprintf(&answer, "Unique line %04d.\n", i)
		}
		anchors := buildCitationAnchors(answer.String())
		encoded, err := json.Marshal(anchors)
		if err != nil || len(anchors) == 0 || len(anchors) > citationMaxAnchors || len(encoded) > citationMaxCatalogBytes {
			t.Fatalf("long=%t anchors=%d bytes=%d err=%v", long, len(anchors), len(encoded), err)
		}
		if !long && len(anchors) != citationMaxAnchors {
			t.Fatalf("short catalogue cap: %d", len(anchors))
		}
		for _, anchor := range anchors {
			if len(anchor.Text) > citationMaxAnchorBytes || strings.Count(answer.String(), anchor.Text) != 1 {
				t.Fatalf("invalid bounded anchor: %+v", anchor)
			}
		}
		again, _ := json.Marshal(buildCitationAnchors(answer.String()))
		if string(encoded) != string(again) {
			t.Fatal("catalogue is not deterministic")
		}
	}
}

func TestCitationAnchorSnapshotValidation(t *testing.T) {
	batch := []prompts.CitationSource{{ID: "0", Content: "Source"}}
	for _, tc := range []struct {
		name, answer, reason string
		anchors              []citationAnchor
	}{
		{"stale", "Second claim.", "anchor_not_found", buildCitationAnchors("First claim.")},
		{"ambiguous", "First claim. First claim.", "ambiguous_anchor", buildCitationAnchors("First claim.")},
		{"duplicate_id", "First claim.", "invalid_anchor", []citationAnchor{{ID: "a1", Text: "First"}, {ID: "a1", Text: "claim"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := applyCitationInsertions(tc.answer, `{"citations":[{"anchor_id":"a1","id":"0"}]}`, batch, tc.anchors)
			var rejected *citationGroundingRejectionError
			if out != tc.answer || !errors.As(err, &rejected) || rejected.reason != tc.reason {
				t.Fatalf("content=%q err=%v want=%s", out, err, tc.reason)
			}
		})
	}
}

func TestGroundingSkipsEmptyAnchorCatalog(t *testing.T) {
	inv := &groundingTestInvoker{}
	previous := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	t.Cleanup(func() { SetDefaultChatInvoker(previous) })
	const answer = "```go\nvalue := 1\n```"
	out, _, err := citationGroundingCall(t.Context(), nil, AgentParam{ModelID: "stub"}, answer, []prompts.CitationSource{{ID: "0", Content: "Source"}})
	if err != nil || out != answer || inv.calls != 0 {
		t.Fatalf("empty catalogue: out=%q err=%v calls=%d", out, err, inv.calls)
	}
}

func insertionTestAnchors(raw string) []citationAnchor {
	insertions, _ := decodeCitationInsertions(raw)
	var anchors []citationAnchor
	seen := make(map[string]bool)
	for _, insertion := range insertions {
		if !seen[insertion.AnchorID] {
			anchors = append(anchors, citationAnchor{ID: insertion.AnchorID, Text: insertion.AnchorID})
			seen[insertion.AnchorID] = true
		}
	}
	return anchors
}

func TestCitationInsertionProposals(t *testing.T) {
	batch := []prompts.CitationSource{{ID: "0", Content: "source"}, {ID: "1", Content: "source"}}
	for _, tc := range []struct{ name, original, proposal, want, reason string }{
		{"empty", "Text.", `{"citations":[]}`, "Text.", ""},
		{"multiple_ids", "Text.", `{"citations":[{"anchor_id":"Text","id":"0"},{"anchor_id":"Text","id":"1"}]}`, "Text [ID:0][ID:1].", ""},
		{"existing", "Text [ID:0].", `{"citations":[{"anchor_id":"Text","id":"1"}]}`, "Text [ID:0][ID:1].", ""},
		{"existing_fullwidth", "Text 【ID:0】.", `{"citations":[{"anchor_id":"Text","id":"1"}]}`, "Text 【ID:0】[ID:1].", ""},
		{"duplicate_fullwidth", "Text 【ID:0】.", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "Text 【ID:0】.", ""},
		{"duplicate_nbsp", "Text\u00a0[ID:0].", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "Text\u00a0[ID:0].", ""},
		{"spans_existing", "First [ID:0]. Second.", `{"citations":[{"anchor_id":"First [ID:0]. Second","id":"1"}]}`, "First [ID:0]. Second [ID:1].", ""},
		{"duplicate", "Text [ID:0].", `{"citations":[{"anchor_id":"Text","id":"0"},{"anchor_id":"Text","id":"0"}]}`, "Text [ID:0].", ""},
		{"duplicate_proposals", "Text.", `{"citations":[{"anchor_id":"Text","id":"0"},{"anchor_id":"Text","id":"0"}]}`, "Text [ID:0].", ""},
		{"unordered", "First. Second.", `{"citations":[{"anchor_id":"Second","id":"1"},{"anchor_id":"First","id":"0"}]}`, "First [ID:0]. Second [ID:1].", ""},
		{"unicode", "中文。 Žltý text.", `{"citations":[{"anchor_id":"中文","id":"0"},{"anchor_id":"Žltý text","id":"1"}]}`, "中文 [ID:0]。 Žltý text [ID:1].", ""},
		{"missing_anchor", "Text.", `{"citations":[{"anchor_id":"Changed","id":"0"}]}`, "Text.", "anchor_not_found"},
		{"normalized_quote", "Text“.", `{"citations":[{"anchor_id":"Text\"","id":"0"}]}`, "Text“.", "anchor_not_found"},
		{"repeated", "Text. Text.", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "Text. Text.", "ambiguous_anchor"},
		{"overlapping", "aaa", `{"citations":[{"anchor_id":"aa","id":"0"}]}`, "aaa", "ambiguous_anchor"},
		{"atomic", "Text.", `{"citations":[{"anchor_id":"Text","id":"0"},{"anchor_id":"Missing","id":"1"}]}`, "Text.", "anchor_not_found"},
		{"unknown_id", "Text.", `{"citations":[{"anchor_id":"Text","id":"future"}]}`, "Text.", "unknown_citation"},
		{"merged_id", "Text.", `{"citations":[{"anchor_id":"Text","id":"0, ID:1"}]}`, "Text.", "malformed_citation"},
		{"trailing_space", "Text next.", `{"citations":[{"anchor_id":"Text ","id":"0"}]}`, "Text next.", "invalid_anchor"},
		{"code", "`Text` next.", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "`Text` next.", "unsafe_anchor"},
		{"inside_url", "https://example.test/Text/more", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "https://example.test/Text/more", "unsafe_anchor"},
		{"after_url", "https://example.test/Text", `{"citations":[{"anchor_id":"Text","id":"0"}]}`, "https://example.test/Text [ID:0]", ""},
		{"inside_marker", "Text [ID:0].", `{"citations":[{"anchor_id":"ID:0","id":"1"}]}`, "Text [ID:0].", "unsafe_anchor"},
		{"inside_word", "Context.", `{"citations":[{"anchor_id":"Con","id":"0"}]}`, "Context.", "unsafe_anchor"},
		{"combining", "a\u0301.", `{"citations":[{"anchor_id":"a","id":"0"}]}`, "a\u0301.", "unsafe_anchor"},
		{"joiner", "\U0001f469\u200d\U0001f4bb.", `{"citations":[{"anchor_id":"\ud83d\udc69","id":"0"}]}`, "\U0001f469\u200d\U0001f4bb.", "unsafe_anchor"},
		{"regional_indicator_pair", "\U0001f1f8\U0001f1f0.", `{"citations":[{"anchor_id":"\ud83c\uddf8","id":"0"}]}`, "\U0001f1f8\U0001f1f0.", "unsafe_anchor"},
		{"full_rewrite", "Text.", "A rewritten answer [ID:0].", "Text.", "invalid_proposal"},
		{"extra_fields", "Text.", `{"citations":[],"answer":"Changed"}`, "Text.", "invalid_proposal"},
		{"duplicate_root", "Text.", `{"citations":[],"citations":[]}`, "Text.", "invalid_proposal"},
		{"duplicate_field", "Text.", `{"citations":[{"anchor_id":"Text","id":"future","id":"0"}]}`, "Text.", "invalid_proposal"},
		{"null", "Text.", `{"citations":null}`, "Text.", "invalid_proposal"},
		{"missing", "Text.", `{}`, "Text.", "invalid_proposal"},
		{"missing_field", "Text.", `{"citations":[{"anchor_id":"Text"}]}`, "Text.", "invalid_proposal"},
		{"non_string", "Text.", `{"citations":[{"anchor_id":"Text","id":0}]}`, "Text.", "invalid_proposal"},
		{"trailing_json", "Text.", `{"citations":[]} {}`, "Text.", "invalid_proposal"},
		{"empty_response", "Text.", "", "Text.", "empty_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := applyCitationInsertions(tc.original, tc.proposal, batch, insertionTestAnchors(tc.proposal))
			if got != tc.want {
				t.Fatalf("content=%q want=%q", got, tc.want)
			}
			if tc.reason != "" {
				var rejection *citationGroundingRejectionError
				if !errors.As(err, &rejection) || rejection.reason != tc.reason {
					t.Fatalf("err=%v, want %s", err, tc.reason)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if validation := validateCitationGrounding(tc.original, got, batch, map[string]bool{"0": true, "1": true}); validation.Reason != "" {
					t.Fatalf("strict guard rejected materialization: %+v", validation)
				}
			}
		})
	}
}

func TestGroundingAnchorCatalogScope(t *testing.T) {
	const answer = "A warehouse has **seventeen bays**."
	inv := &groundingTestInvoker{responses: []string{`{"citations":[{"anchor_id":"a1","id":"0"}]}`}}
	previous := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	t.Cleanup(func() { SetDefaultChatInvoker(previous) })
	batch := []prompts.CitationSource{{ID: "0", Content: "The facility contains 17 bays."}}
	out, _, err := citationGroundingCall(t.Context(), nil, AgentParam{ModelID: "stub"}, answer, batch)
	if err != nil || out != "A warehouse has **seventeen bays [ID:0]**." {
		t.Errorf("answer-anchored proposal failed: out=%q err=%v", out, err)
	}
	user := inv.lastReq.Messages[1].Content
	prefix := "<immutable_answer>\n" + answer + "\n</immutable_answer>\n<answer_anchors>\n"
	if !strings.HasPrefix(user, prefix) || !strings.HasSuffix(user, "\n</answer_anchors>") {
		t.Fatalf("answer/catalogue boundary missing: %q", user)
	}
	var anchors []citationAnchor
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(user, prefix), "\n</answer_anchors>")), &anchors); err != nil || len(anchors) != 1 || anchors[0].ID != "a1" || anchors[0].Text != "A warehouse has **seventeen bays" {
		t.Fatalf("catalogue=%+v err=%v", anchors, err)
	}
	if !strings.Contains(inv.lastReq.Messages[0].Content, "Never return answer text") {
		t.Error("grounding must select IDs instead of copying text")
	}
}

func TestCitationInsertionAnchorIDProtocol(t *testing.T) {
	const answer = "A warehouse has **seventeen bays**."
	const valid = `{"citations":[{"anchor_id":"a1","id":"0"}]}`
	batch := []prompts.CitationSource{{ID: "0", Content: "The facility contains 17 bays."}}
	for _, tc := range []struct{ name, proposal, reason string }{
		{"answer_locator", valid, ""},
		{"source_quote_is_not_id", `{"citations":[{"anchor_id":"The facility contains 17 bays","id":"0"}]}`, "unknown_anchor"},
		{"unknown_id_is_atomic", `{"citations":[{"anchor_id":"a1","id":"0"},{"anchor_id":"a2","id":"0"}]}`, "unknown_anchor"},
		{"wrapper_is_not_id", `{"citations":[{"anchor_id":"<immutable_answer>","id":"0"}]}`, "unknown_anchor"},
		{"generic_quote_field", `{"citations":[{"quote":"seventeen bays","id":"0"}]}`, "invalid_proposal"},
		{"legacy_answer_quote", `{"citations":[{"answer_quote":"seventeen bays","id":"0"}]}`, "invalid_proposal"},
		{"mixed_protocol", `{"citations":[{"anchor_id":"a1","answer_quote":"seventeen bays","id":"0"}]}`, "invalid_proposal"},
		{"duplicate_anchor_id", `{"citations":[{"anchor_id":"a1","anchor_id":"a1","id":"0"}]}`, "invalid_proposal"},
		{"literal_control_character", strings.ReplaceAll(valid, "a1", "a\n1"), "invalid_proposal"},
		{"markdown_fence", "```json\n" + valid + "\n```", "invalid_proposal"},
		{"null_anchor", `{"citations":[{"anchor_id":null,"id":"0"}]}`, "invalid_proposal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := applyCitationInsertions(answer, tc.proposal, batch, buildCitationAnchors(answer))
			if tc.reason == "" {
				if err != nil || out != "A warehouse has **seventeen bays [ID:0]**." {
					t.Fatalf("answer locator failed: out=%q err=%v", out, err)
				}
				return
			}
			var rejected *citationGroundingRejectionError
			if out != answer || !errors.As(err, &rejected) || rejected.reason != tc.reason {
				t.Fatalf("content=%q err=%v, want unchanged answer / %s", out, err, tc.reason)
			}
		})
	}
}

func TestCitationInsertionPrivateFixture(t *testing.T) {
	raw := os.Getenv("RAGFLOW_GROUNDING_INSERTION_FIXTURE")
	if raw == "" {
		t.Skip("private insertion fixture not supplied")
	}
	var fixture struct {
		Answer   string
		Proposal string
		Sources  []prompts.CitationSource
	}
	if err := json.Unmarshal([]byte(raw), &fixture); err != nil {
		t.Fatalf("invalid private fixture: %T", err)
	}
	out, stats, err := applyCitationInsertions(fixture.Answer, fixture.Proposal, fixture.Sources, buildCitationAnchors(fixture.Answer))
	if err != nil {
		t.Fatalf("private fixture rejected: parsed=%t proposals=%d err=%v", stats.Parsed, stats.Count, err)
	}
	ids := make(map[string]bool)
	for _, source := range fixture.Sources {
		ids[source.ID] = true
	}
	validation := validateCitationGrounding(fixture.Answer, out, fixture.Sources, ids)
	if validation.Reason != "" || validation.AddedCitations == 0 {
		t.Fatalf("private fixture validation: reason=%s added=%d", validation.Reason, validation.AddedCitations)
	}
	t.Logf("private fixture: proposals=%d valid_ids=%d added=%d invalid=%d", stats.Count, stats.ValidIDs, validation.AddedCitations, validation.InvalidCitations)
}

func TestCitationInsertionLimitsAndStats(t *testing.T) {
	batch := []prompts.CitationSource{{ID: "0", Content: "source"}}
	anchors := []citationAnchor{{ID: "Text", Text: "Text"}}
	_, stats, err := applyCitationInsertions("Text.", `{"citations":[{"anchor_id":"Text","id":"0"},{"anchor_id":"Text","id":"missing"}]}`, batch, anchors)
	if err == nil || !stats.Parsed || stats.Count != 2 || stats.ValidIDs != 1 || stats.InvalidIDs != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	tooMany := `{"citations":[` + strings.Repeat(`{"anchor_id":"Text","id":"0"},`, 128) + `{"anchor_id":"Text","id":"0"}]}`
	if _, _, err := applyCitationInsertions("Text.", tooMany, batch, anchors); err == nil {
		t.Fatal("more than 128 proposals must fail")
	}
	if _, _, err := applyCitationInsertions("Text.", "x"+strings.Repeat(" ", citationGroundingBatchChars), batch, anchors); err == nil {
		t.Fatal("oversized response must fail")
	}
	var proposals []string
	for i := 0; i < 5; i++ {
		id := fmt.Sprint(i)
		batch = append(batch, prompts.CitationSource{ID: id, Content: "source"})
		proposals = append(proposals, fmt.Sprintf(`{"anchor_id":"Text","id":%q}`, id))
	}
	out, _, err := applyCitationInsertions("Text.", `{"citations":[`+strings.Join(proposals, ",")+`]}`, batch, anchors)
	var rejected *citationGroundingRejectionError
	if out != "Text." || !errors.As(err, &rejected) || rejected.reason != "citation_limit" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestGrounding_Applied(t *testing.T) {
	inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{`{"citations":[{"anchor_id":"a1","id":"0"}]}`}}}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "original answer"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{
		{"id": "0", "content": "the source content"},
	})
	ctx := runtime.WithState(t.Context(), state)
	var streamed string
	var deltas int
	ctx = runtime.WithAgentMessageEmitter(ctx, func(content, _ string) {
		streamed += content
		deltas++
	})

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got, want := out["content"], "original answer [ID:0]"; got != want {
		t.Errorf("content=%v, want %v", got, want)
	}
	if got := out["grounding_status"]; got != "applied" {
		t.Errorf("grounding_status=%v, want 'applied'", got)
	}
	if inv.calls != 1 {
		t.Errorf("expected 1 chat call, got %d", inv.calls)
	}
	// Grounded deltas are buffered: the client sees only the final
	// emission of the grounded answer, once.
	if inv.streamCalls != 1 || deltas != 1 || streamed != "original answer [ID:0]" {
		t.Errorf("stream calls=%d, deltas=%d, streamed=%q, want 1 / 1 / original answer [ID:0]", inv.streamCalls, deltas, streamed)
	}
	// System message should contain the citation prompt + sources block.
	if got := inv.lastReq.Messages[0].Role; got != schema.System {
		t.Errorf("first message role=%v, want System", got)
	}
	if !contains(inv.lastReq.Messages[0].Content, "ID: 0") {
		t.Errorf("system prompt missing source block: %q", inv.lastReq.Messages[0].Content)
	}
	if !strings.Contains(inv.lastReq.Messages[0].Content, "you do not return or copy answer text") {
		t.Error("grounding prompt must prohibit answer rewriting")
	}
}

func TestGrounding_StructuredEmitsCleanedContentOnce(t *testing.T) {
	inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{
		responses: []string{"```json\n{\"id\":1}\n```"},
	}}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "```json\n{\"id\":1}\n```"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{
		{"id": "0", "content": "the source content"},
	})
	ctx := runtime.WithState(t.Context(), state)
	var streamed string
	var deltas int
	ctx = runtime.WithAgentMessageEmitter(ctx, func(content, _ string) {
		streamed += content
		deltas++
	})

	c := NewAgentComponent(agentParamFromMap(map[string]any{
		"model_id": "stub",
		"cite":     true,
		"outputs": map[string]any{
			"structured": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "integer"},
				},
				"required": []any{"id"},
			},
		},
	}))
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if _, ok := out["structured"].(map[string]any); !ok {
		t.Fatalf("structured=%T (%v)", out["structured"], out["structured"])
	}
	if deltas != 1 {
		t.Fatalf("deltas=%d, want 1 (grounding must not emit before the cleaned answer)", deltas)
	}
	if streamed != out["content"] {
		t.Fatalf("streamed=%q, content=%q", streamed, out["content"])
	}
	if strings.Contains(streamed, "```") {
		t.Fatalf("streamed fenced JSON %q", streamed)
	}
}

// TestGrounding_NoChunks: Cite=true but state has no chunks → no
// grounding call, status reflects "no_chunks".
func TestGrounding_NoChunks(t *testing.T) {
	inv := &groundingTestInvoker{}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "answer"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	// No SetRetrievalChunks — state has no chunks recorded.
	ctx := runtime.WithState(t.Context(), state)

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got, want := out["content"], "answer"; got != want {
		t.Errorf("content=%v, want %v (no grounding should be applied)", got, want)
	}
	if got := out["grounding_status"]; got != "no_chunks" {
		t.Errorf("grounding_status=%v, want 'no_chunks'", got)
	}
	if inv.calls != 0 {
		t.Errorf("expected 0 chat calls, got %d", inv.calls)
	}
}

// TestGrounding_CiteFalse: Cite=false → no grounding call, no
// grounding_status key.
func TestGrounding_CiteFalse(t *testing.T) {
	inv := &groundingTestInvoker{}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "answer"}, nil
	})

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: false})
	out, err := c.Invoke(t.Context(), nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if _, ok := out["grounding_status"]; ok {
		t.Errorf("grounding_status should be absent when Cite=false, got %v", out["grounding_status"])
	}
	if inv.calls != 0 {
		t.Errorf("expected 0 chat calls, got %d", inv.calls)
	}
}

// TestGrounding_LLMError: grounding LLM call fails → original
// content is preserved, status reflects the error.
func TestGrounding_LLMError(t *testing.T) {
	errInv := &errInvoker{err: errors.New("llm down")}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(errInv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "original"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "x"}})
	ctx := runtime.WithState(t.Context(), state)

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got, want := out["content"], "original"; got != want {
		t.Errorf("content=%v, want %v (original preserved on grounding failure)", got, want)
	}
	got, _ := out["grounding_status"].(string)
	if got == "" || got[:6] != "error:" {
		t.Errorf("grounding_status=%q, want 'error: ...'", got)
	}
}

// TestGrounding_EmptyContent: grounding LLM returns empty
// content → original is preserved.
func TestGrounding_EmptyContent(t *testing.T) {
	inv := &groundingTestInvoker{responses: []string{""}}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "original"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "x"}})
	ctx := runtime.WithState(t.Context(), state)

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got, want := out["content"], "original"; got != want {
		t.Errorf("content=%v, want %v (empty grounding should preserve original)", got, want)
	}
}

// TestGrounding_HeldContentEmittedOnce: when cite=true holds answer
// deltas during the ReAct stream, the grounded final answer still reaches
// the client and is not duplicated at the end.
func TestGrounding_HeldContentEmittedOnce(t *testing.T) {
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(&groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{`{"citations":[{"anchor_id":"a1","id":"0"}]}`}}})
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{
			Role:    schema.Assistant,
			Content: "answer without citations",
		}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "x"}})
	ctx := runtime.WithState(t.Context(), state)
	var contentEvents []string
	ctx = runtime.WithAgentMessageEmitter(ctx, func(content, _ string) {
		if content != "" {
			contentEvents = append(contentEvents, content)
		}
	})

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got, want := out["content"], "answer without citations [ID:0]"; got != want {
		t.Errorf("content=%v, want %v", got, want)
	}
	joined := strings.Join(contentEvents, "")
	if joined != "answer without citations [ID:0]" {
		t.Errorf("content events=%v, joined=%q, want answer without citations [ID:0]", contentEvents, joined)
	}
}

// TestGrounding_PartialStreamFailure_FallsBack: grounding deltas are
// buffered, so a mid-stream failure leaks nothing to the client — the
// invocation succeeds with the original answer and an error status.
func TestGrounding_PartialStreamFailure_FallsBack(t *testing.T) {
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(groundingPartialFailureInvoker{})
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "original"}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "x"}})
	ctx := runtime.WithState(t.Context(), state)
	var emitted []string
	ctx = runtime.WithAgentMessageEmitter(ctx, func(content, _ string) {
		if content != "" {
			emitted = append(emitted, content)
		}
	})

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got := out["content"]; got != "original" {
		t.Errorf("content=%v, want original answer on grounding failure", got)
	}
	got, _ := out["grounding_status"].(string)
	if !strings.HasPrefix(got, "error:") {
		t.Errorf("grounding_status=%q, want 'error: ...'", got)
	}
	if len(emitted) != 1 || emitted[0] != "original" {
		t.Errorf("emitted=%v, want exactly one emission of the original answer", emitted)
	}
}

// TestGrounding_BatchedChunks: a chunk set larger than one batch budget
// is grounded through multiple sequential calls, each feeding its output
// to the next.
func TestGrounding_BatchedChunks(t *testing.T) {
	inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{`{"citations":[{"anchor_id":"a1","id":"0"}]}`, `{"citations":[{"anchor_id":"a1","id":"13"}]}`, `{"citations":[{"anchor_id":"a1","id":"26"}]}`}}}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "original"}, nil
	})

	// 30 chunks x 3000 chars exceeds the 40k batch budget => >=3 batches.
	var chunks []map[string]any
	for i := 0; i < 30; i++ {
		chunks = append(chunks, map[string]any{"id": fmt.Sprintf("%d", i), "content": strings.Repeat("x", 3100)})
	}
	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks(chunks)
	ctx := runtime.WithState(t.Context(), state)

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if inv.calls < 2 {
		t.Fatalf("expected multiple grounding calls, got %d", inv.calls)
	}
	if got := out["content"]; got != "original [ID:0][ID:13][ID:26]" {
		t.Errorf("content=%v, want original answer with citations from all batches", got)
	}
	if got := out["grounding_status"]; got != "applied" {
		t.Errorf("grounding_status=%v, want 'applied'", got)
	}
}

func TestCitationGroundingAnchorsMatchCanonicalPrefixes(t *testing.T) {
	for _, text := range []string{
		"Prvá veta [ID:0].\nDruhá veta [ID:1].",
		"a[ID:0] [ID:1]b", "a[ID:0]\u00a0[ID:1]b", "a \n [ID:0]b [ID:1]",
		"甲 乙 [ID:0]。 丙 [ID:1]", "[ID:0]\t text [ID: 1 ] [ID:0]",
	} {
		want := make(map[string]int)
		for _, span := range citationGroundingMarkerRe.FindAllStringIndex(text, -1) {
			id := citationGroundingIDRe.FindStringSubmatch(text[span[0]:span[1]])[1]
			want[fmt.Sprintf("%d:%s", len(citationGroundingText(text[:span[0]])), id)]++
		}
		got := citationGroundingAnchors(text, map[string]bool{"0": true, "1": true})
		if len(got) != len(want) {
			t.Fatalf("anchors=%v want=%v", got, want)
		}
		for anchor, count := range want {
			if got[anchor] != count {
				t.Fatalf("anchors=%v want=%v", got, want)
			}
		}
	}
}

func TestGroundingDoesNotReuseUnseenPriorSourceForNewClaims(t *testing.T) {
	validation := validateCitationGrounding("Prvá veta [ID:1]. Druhá veta.", "Prvá veta [ID:1]. Druhá veta [ID:1][ID:0].",
		[]prompts.CitationSource{{ID: "0", Content: "Current source"}}, map[string]bool{"0": true, "1": true})
	if validation.Reason != "source_not_in_batch" || validation.AddedCitations != 0 {
		t.Fatalf("validation=%+v", validation)
	}
}

func TestFinalAnswerCitationValidation(t *testing.T) {
	refs := []map[string]any{{"id": "9f3f90ff9766dcff", "chunk_id": "9f3f90ff9766dcff", "content": "Source"}, {"id": "0", "content": ""}, {"chunk_id": "alias", "content": "Source"}}
	for _, tc := range []struct {
		name, input, want, status        string
		noRefs                           bool
		removed, valid, literal, pending int
	}{
		{"observed_typo", "Áno [ID:9f3f90ff9766dcff][ID:9f3f90ff90ff9766dcff].", "Áno [ID:9f3f90ff9766dcff].", "invalid_removed", false, 1, 1, 0, 0},
		{"valid_alias_and_empty_content", "Text [ID:alias][ID:0].", "Text [ID:alias][ID:0].", "valid", false, 0, 2, 0, 0},
		{"fullwidth", "Text 【ID:0】 【ID:bad】.", "Text 【ID:0】.", "invalid_removed", false, 1, 1, 0, 0},
		{"merged", "Text [ID:0, ID:alias].", "Text [ID:0, ID:alias].", "unresolved_markers", false, 0, 0, 0, 1},
		{"no_refs", "Text [ID:0].", "Text.", "no_references", true, 1, 0, 0, 0},
		{"no_citations", "Rok [2026], dokument ID:abc.", "Rok [2026], dokument ID:abc.", "no_citations", true, 0, 0, 0, 0},
		{"partial_marker", "Text [ID:unfinished", "Text [ID:unfinished", "unresolved_markers", false, 0, 0, 0, 1},
		{"partial_multiline", "Text [ID:unfinished\n\nDôležitý fakt [ID:0].", "Text [ID:unfinished\n\nDôležitý fakt [ID:0].", "unresolved_markers", false, 0, 1, 0, 1},
		{"partial_nested", "Text [ID:unfinished dôležitý fakt [ID:0].", "Text [ID:unfinished dôležitý fakt [ID:0].", "unresolved_markers", false, 0, 1, 0, 1},
		{"ambiguous_text", "Text [ID:Sem patrí dôležitá poznámka].", "Text [ID:Sem patrí dôležitá poznámka].", "unresolved_markers", false, 0, 0, 0, 1},
		{"inline_code", "Ukážka `[ID:bad]`; text [ID:bad].", "Ukážka `[ID:bad]`; text.", "invalid_removed", false, 1, 0, 1, 0},
		{"fenced_code", "```text\n[ID:bad]\n```\nText [ID:bad].", "```text\n[ID:bad]\n```\nText.", "invalid_removed", false, 1, 0, 1, 0},
		{"link_destination", "[Súbor](https://example.test/a[ID:bad]) text [ID:bad].", "[Súbor](https://example.test/a[ID:bad]) text.", "invalid_removed", false, 1, 0, 1, 0},
		{"bare_url", "https://example.test/a[ID:bad] text [ID:bad].", "https://example.test/a[ID:bad] text.", "invalid_removed", false, 1, 0, 1, 0},
		{"escaped_literal", "Ukážka \\[ID:bad]; text [ID:bad].", "Ukážka \\[ID:bad]; text.", "invalid_removed", false, 1, 0, 1, 0},
		{"bold", "**Áno [ID:bad]** [ID:0].", "**Áno** [ID:0].", "invalid_removed", false, 1, 1, 0, 0},
		{"opening_emphasis", "Text [ID:bad]*ďalej* [ID:0].", "Text *ďalej* [ID:0].", "invalid_removed", false, 1, 1, 0, 0},
		{"word_boundary", "word [ID:bad]next", "word next", "invalid_removed", false, 1, 0, 0, 0},
		{"mismatched_brackets", "Text [ID:0】.", "Text [ID:0】.", "unresolved_markers", false, 0, 0, 0, 1},
		{"image_payload", "![graf](https://example.test/image.png) [ID:bad]", "![graf](https://example.test/image.png) ", "invalid_removed", false, 1, 0, 0, 0},
		{"bold_marker_only", "**[ID:bad]**", "****", "empty_after_cleanup", false, 1, 0, 0, 0},
		{"heading_marker_only", "## [ID:bad]", "## ", "empty_after_cleanup", false, 1, 0, 0, 0},
		{"marker_only", "[ID:bad]", "", "empty_after_cleanup", false, 1, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := refs
			if tc.noRefs {
				sources = nil
			}
			got := validateFinalAnswerCitations(tc.input, sources)
			if got.Content != tc.want || got.Status != tc.status || got.RemovedCount != tc.removed || got.ValidCount != tc.valid || got.LiteralCount != tc.literal || got.UnresolvedCount != tc.pending {
				t.Fatalf("validation=%+v, want content=%q status=%s removed=%d valid=%d literal=%d unresolved=%d", got, tc.want, tc.status, tc.removed, tc.valid, tc.literal, tc.pending)
			}
			if again := validateFinalAnswerCitations(got.Content, sources); again.Content != got.Content || again.RemovedCount != 0 {
				t.Fatal("final cleanup must be idempotent")
			}
		})
	}
}

func TestFinalCitationsDoNotInferPositionalIDs(t *testing.T) {
	got := validateFinalAnswerCitations("Áno [ID:0].", []map[string]any{{"id": "9f3f90ff9766dcff", "content": "Source"}})
	if got.Content != "Áno." || got.RemovedCount != 1 || got.ValidCount != 0 {
		t.Fatalf("a source at position zero must not invent source ID 0: %+v", got)
	}
}

func TestFinalCitationCleanupAfterGroundingFailure(t *testing.T) {
	original := "Áno [ID:9f3f90ff9766dcff][ID:9f3f90ff90ff9766dcff]."
	for _, providerError := range []bool{false, true} {
		previous := getDefaultChatInvoker()
		if providerError {
			SetDefaultChatInvoker(&errInvoker{err: errors.New("provider failed")})
		} else {
			SetDefaultChatInvoker(&groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{"A rewritten answer [ID:9f3f90ff9766dcff]."}}})
		}
		withAgentRunner(t, func(context.Context, AgentParam) (*schema.Message, error) {
			return schema.AssistantMessage(original, nil), nil
		})
		state := canvas.NewCanvasState("run", "session")
		state.SetRetrievalChunks([]map[string]any{{"id": "9f3f90ff9766dcff", "content": "Source"}})
		var emitted []string
		ctx := runtime.WithAgentMessageEmitter(runtime.WithState(t.Context(), state), func(content, _ string) {
			if content != "" {
				emitted = append(emitted, content)
			}
		})
		out, err := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true}).Invoke(ctx, nil, map[string]any{"user_prompt": "question"})
		SetDefaultChatInvoker(previous)
		if err != nil {
			t.Fatal(err)
		}
		want := "Áno [ID:9f3f90ff9766dcff]."
		if out["content"] != want || out["citation_validation_status"] != "invalid_removed" || out["removed_citation_count"] != 1 || out["final_valid_citation_count"] != 1 || out["final_citation_count"] != 1 || out["citation_count_before_validation"] != 2 || out["unresolved_citation_count"] != 0 || len(emitted) != 1 || emitted[0] != want {
			t.Fatalf("out=%v emitted=%q", out, emitted)
		}
	}
}

func TestFinalCitationEmissionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, original, want, status      string
		cite, streamed, noRefs, wantError bool
		removed, unresolved               int
	}{
		{"no_refs", "Text [ID:0].", "Text.", "no_references", true, false, true, false, 1, 0},
		{"cite_disabled", "Text [ID:bad].", "Text [ID:bad].", "", false, false, false, false, 0, 0},
		{"already_streamed", "Text [ID:bad].", "Text [ID:bad].", "skipped_streamed", true, true, false, false, 0, 1},
		{"marker_only", "[ID:bad]", "", "", true, false, true, true, 0, 0},
		{"bold_marker_only", "**[ID:bad]**", "", "", true, false, true, true, 0, 0},
		{"partial_marker", "Text [ID:unfinished", "Text [ID:unfinished", "unresolved_markers", true, false, false, false, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := getDefaultChatInvoker()
			SetDefaultChatInvoker(&errInvoker{err: errors.New("provider failed")})
			t.Cleanup(func() { SetDefaultChatInvoker(previous) })
			withAgentRunner(t, func(ctx context.Context, _ AgentParam) (*schema.Message, error) {
				if tc.streamed {
					runtime.EmitAgentMessage(ctx, tc.original, "")
				}
				return schema.AssistantMessage(tc.original, nil), nil
			})
			state := canvas.NewCanvasState("run", "session")
			if !tc.noRefs {
				state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "Source"}})
			}
			var emitted []string
			ctx := runtime.WithAgentMessageEmitter(runtime.WithState(t.Context(), state), func(content, _ string) {
				if content != "" {
					emitted = append(emitted, content)
				}
			})
			out, err := NewAgentComponent(AgentParam{ModelID: "stub", Cite: tc.cite}).Invoke(ctx, nil, map[string]any{"user_prompt": "question"})
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "no answer text after citation validation") || len(emitted) != 0 {
					t.Fatalf("err=%v emitted=%q", err, emitted)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out["content"] != tc.want || len(emitted) != 1 || emitted[0] != tc.want {
				t.Fatalf("out=%v emitted=%q", out, emitted)
			}
			if tc.cite {
				if out["citation_validation_status"] != tc.status || out["removed_citation_count"] != tc.removed || out["unresolved_citation_count"] != tc.unresolved {
					t.Fatalf("out=%v", out)
				}
			} else if _, present := out["citation_validation_status"]; present {
				t.Fatal("cite=false must not silently change streamed citation behavior")
			}
		})
	}
}

func TestGroundingPreservesTextAndCitationIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, original, candidate, want, status string
	}{
		{"valid_addition", "Ochrana je potrebná.", "Ochrana je potrebná [ID:0].", "Ochrana je potrebná [ID:0].", "applied"},
		{"valid_hex", "Áno.", "Áno [ID:e52600578f031081].", "Áno [ID:e52600578f031081].", "applied"},
		{"rewritten_number", "Výška je 136,200 m.", "Výška je 136,20 m [ID:0].", "Výška je 136,200 m.", "rejected: content_changed"},
		{"changed_fact", "Ochrana je potrebná.", "Ochrana nie je potrebná [ID:0].", "Ochrana je potrebná.", "rejected: content_changed"},
		{"meta_reply", "Ochrana je potrebná.", "Please share the text you'd like me to cite.", "Ochrana je potrebná.", "rejected: content_changed"},
		{"appended_note", "Požiadavky sú A a B.", "Požiadavky sú A a B [ID:0].\n\nPoznámka: niektoré ID neboli nájdené.", "Požiadavky sú A a B.", "rejected: content_changed"},
		{"unknown_id", "Ochrana je potrebná.", "Ochrana je potrebná [ID:unknown].", "Ochrana je potrebná.", "rejected: unknown_citation"},
		{"merged_ids", "Ochrana je potrebná.", "Ochrana je potrebná [ID:0, ID:1].", "Ochrana je potrebná.", "rejected: malformed_citation"},
		{"marker_only", "Ochrana je potrebná.", "[ID:0]", "Ochrana je potrebná.", "rejected: empty_response"},
		{"format_only", "Ochrana je potrebná.", "Ochrana  je potrebná.", "Ochrana je potrebná.", "unchanged"},
		{"changed_layout_with_citation", "Prvá veta.\n\nDruhá veta.", "Prvá veta. Druhá veta [ID:0].", "Prvá veta.\n\nDruhá veta.", "rejected: format_changed"},
		{"removed_existing", "Prvá veta [ID:0]. Druhá veta.", "Prvá veta. Druhá veta [ID:1].", "Prvá veta [ID:0]. Druhá veta.", "rejected: existing_citation_changed"},
		{"moved_existing", "Prvá veta [ID:0]. Druhá veta.", "Prvá veta. Druhá veta [ID:0][ID:1].", "Prvá veta [ID:0]. Druhá veta.", "rejected: existing_citation_changed"},
		{"lost_duplicate", "Prvá veta [ID:0]. Druhá veta [ID:0].", "Prvá veta [ID:0]. Druhá veta [ID:1].", "Prvá veta [ID:0]. Druhá veta [ID:0].", "rejected: existing_citation_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := []prompts.CitationSource{{ID: "0", Content: "First source"}, {ID: "1", Content: "Second source"}, {ID: "e52600578f031081", Content: "Hash source"}}
			validation := validateCitationGrounding(tc.original, tc.candidate, batch, map[string]bool{"0": true, "1": true, "e52600578f031081": true})
			content, status := tc.original, "unchanged"
			if validation.Reason != "" {
				status = "rejected: " + validation.Reason
			} else if validation.AddedCitations > 0 {
				content, status = tc.candidate, "applied"
			}
			if content != tc.want || status != tc.status {
				t.Fatalf("content=%q status=%q; want %q / %q", content, status, tc.want, tc.status)
			}
		})
	}
}

func TestGroundingRejectedBatchDoesNotBlockLaterBatches(t *testing.T) {
	const first = `{"citations":[{"anchor_id":"a1","id":"0"}]}`
	const second = `{"citations":[{"anchor_id":"a2","id":"13"}]}`
	const third = `{"citations":[{"anchor_id":"a3","id":"26"}]}`
	const empty = `{"citations":[]}`
	for _, tc := range []struct {
		name, want, reason string
		responses          []string
	}{
		{"invalid_json", "First. Second [ID:13]. Third [ID:26].", "invalid_proposal", []string{"not JSON", second, third}},
		{"missing_anchor", "First. Second [ID:13]. Third.", "unknown_anchor", []string{`{"citations":[{"anchor_id":"missing","id":"0"}]}`, second, empty}},
		{"future_source", "First. Second [ID:13]. Third.", "unknown_citation", []string{`{"citations":[{"anchor_id":"a1","id":"13"}]}`, second, empty}},
		{"accepted_rejected_accepted", "First [ID:0]. Second. Third [ID:26].", "unknown_anchor", []string{first, `{"citations":[{"anchor_id":"missing","id":"13"}]}`, third}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: tc.responses}}
			previous := getDefaultChatInvoker()
			SetDefaultChatInvoker(inv)
			t.Cleanup(func() { SetDefaultChatInvoker(previous) })
			var chunks []prompts.CitationSource
			for i := 0; i < 39; i++ {
				chunks = append(chunks, prompts.CitationSource{ID: fmt.Sprint(i), Content: strings.Repeat("x", citationGroundingMaxChunkChars)})
			}
			got, err := applyCitationGrounding(t.Context(), nil, AgentParam{ModelID: "stub", Cite: true}, "First. Second. Third.", chunks)
			var rejected *citationGroundingRejectionError
			if got != tc.want || !errors.As(err, &rejected) || rejected.reason != tc.reason {
				t.Fatalf("content=%q err=%v, want %q / %s", got, err, tc.want, tc.reason)
			}
			if inv.calls != 3 || inv.streamCalls != 3 {
				t.Fatalf("calls=%d stream_calls=%d, want one call per batch", inv.calls, inv.streamCalls)
			}
			if tc.name == "invalid_json" && !strings.HasPrefix(inv.lastReq.Messages[1].Content, "<immutable_answer>\nFirst. Second [ID:13]. Third.\n</immutable_answer>\n<answer_anchors>") {
				t.Fatalf("later batch did not receive the last accepted answer: %q", inv.lastReq.Messages[1].Content)
			}
		})
	}
}

func TestGroundingRejectedBatchesRemainBounded(t *testing.T) {
	inv := &groundingTestInvoker{responses: []string{"not JSON"}}
	previous := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	t.Cleanup(func() { SetDefaultChatInvoker(previous) })
	var chunks []prompts.CitationSource
	for i := 0; i < (citationGroundingMaxBatches+1)*14; i++ {
		chunks = append(chunks, prompts.CitationSource{ID: fmt.Sprint(i), Content: strings.Repeat("x", citationGroundingMaxChunkChars)})
	}
	got, err := applyCitationGrounding(t.Context(), nil, AgentParam{ModelID: "stub", Cite: true}, "Original.", chunks)
	if got != "Original." || err == nil || inv.calls != citationGroundingMaxBatches {
		t.Fatalf("content=%q err=%v calls=%d, want original answer and capped calls", got, err, inv.calls)
	}
}

func TestGroundingCancellationStopsRemainingBatches(t *testing.T) {
	for _, cancelBefore := range []bool{true, false} {
		t.Run(fmt.Sprint(cancelBefore), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inv := &groundingTestInvoker{responses: []string{"not JSON", `{"citations":[{"anchor_id":"a1","id":"13"}]}`}}
			wantCalls := 1
			if cancelBefore {
				cancel()
				wantCalls = 0
			} else {
				inv.cancelAfterCall = cancel
			}
			previous := getDefaultChatInvoker()
			SetDefaultChatInvoker(inv)
			t.Cleanup(func() { SetDefaultChatInvoker(previous) })
			var chunks []prompts.CitationSource
			for i := 0; i < 14; i++ {
				chunks = append(chunks, prompts.CitationSource{ID: fmt.Sprint(i), Content: strings.Repeat("x", citationGroundingMaxChunkChars)})
			}
			got, err := applyCitationGrounding(ctx, nil, AgentParam{ModelID: "stub", Cite: true}, "Original.", chunks)
			if got != "Original." || !errors.Is(err, context.Canceled) || inv.calls != wantCalls {
				t.Fatalf("content=%q err=%v calls=%d, want cancellation after %d calls", got, err, inv.calls, wantCalls)
			}
		})
	}
}

func TestGroundingBatchFailurePreservesAcceptedContent(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, want, status string
		failAt, calls                     int
	}{
		{"rejected_later", `{"citations":[{"anchor_id":"a1","id":"0"}]}`, `{"citations":[{"anchor_id":"missing","id":"13"}]}`, "original [ID:0]", "rejected: unknown_anchor", 0, 3},
		{"provider_error_later", `{"citations":[{"anchor_id":"a1","id":"0"}]}`, "", "original [ID:0]", "error:", 2, 2},
		{"future_source_not_visible", `{"citations":[{"anchor_id":"a1","id":"13"}]}`, "", "original", "rejected: unknown_citation", 0, 3},
		{"rejected_then_accepted", "not JSON", `{"citations":[{"anchor_id":"a1","id":"13"}]}`, "original [ID:13]", "rejected: invalid_proposal", 0, 3},
		{"rejected_then_provider_error", "not JSON", "", "original", "error:", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := &groundingStreamingInvoker{groundingTestInvoker: groundingTestInvoker{responses: []string{tc.first, tc.second}, failAt: tc.failAt}}
			previous := getDefaultChatInvoker()
			SetDefaultChatInvoker(inv)
			t.Cleanup(func() { SetDefaultChatInvoker(previous) })
			withAgentRunner(t, func(context.Context, AgentParam) (*schema.Message, error) {
				return schema.AssistantMessage("original", nil), nil
			})
			state := canvas.NewCanvasState("run", "session")
			var chunks []map[string]any
			for i := 0; i < 30; i++ {
				chunks = append(chunks, map[string]any{"id": fmt.Sprint(i), "content": strings.Repeat("x", 3000)})
			}
			state.SetRetrievalChunks(chunks)
			var emitted []string
			ctx := runtime.WithAgentMessageEmitter(runtime.WithState(t.Context(), state), func(content, _ string) {
				if content != "" {
					emitted = append(emitted, content)
				}
			})
			out, err := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true}).Invoke(ctx, nil, map[string]any{"user_prompt": "question"})
			if err != nil {
				t.Fatal(err)
			}
			status, _ := out["grounding_status"].(string)
			if out["content"] != tc.want || !strings.HasPrefix(status, tc.status) || inv.calls != tc.calls {
				t.Fatalf("content=%q status=%q calls=%d", out["content"], status, inv.calls)
			}
			if len(emitted) != 1 || emitted[0] != tc.want {
				t.Fatalf("emitted=%q, want exactly one accepted answer", emitted)
			}
		})
	}
}

type errInvoker struct {
	err error
}

func (e *errInvoker) Invoke(_ context.Context, _ *gorm.DB, _ ChatInvokeRequest) (*ChatInvokeResponse, error) {
	return nil, e.err
}

// contains is a tiny strings.Contains alias kept local to avoid an
// extra import in this single-use case.
func contains(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// TestCitationGroundingHasSubstantiveText: marker-only strings are rejected;
// real answer text (with or without markers) is accepted.
func TestCitationGroundingHasSubstantiveText(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"   ", false},
		{"[ID:0]", false},
		{"[ID:0] [ID:1]", false},
		{"[ID: 0]\n[ID:1]", false},
		{"[ID:simple-0]", false},
		{"[ID:ck-1]", false},
		{"[ID:simple-0] [ID:ck-1]", false},
		{"[ID: simple-0]", false},
		{"[2026]", true},
		{"  [2026]  ", true},
		{"The reimbursement request requires manager approval.", true},
		{"The reimbursement request requires manager approval. [ID:0]", true},
		{"The reimbursement request requires manager approval. [ID:simple-0]", true},
		{"[ID:oops more [link] end", true},
		{"答案[ID:0]", true},
		{"答案[ID:ck-1]", true},
	}
	for _, tc := range cases {
		if got := citationGroundingHasSubstantiveText(tc.in); got != tc.want {
			t.Errorf("citationGroundingHasSubstantiveText(%q)=%v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestGrounding_MarkerOnlyFallsBack: non-streaming grounding that returns
// only [ID:…] markers must keep the first-pass answer (#20613).
func TestGrounding_MarkerOnlyFallsBack(t *testing.T) {
	inv := &groundingTestInvoker{responses: []string{"[ID:0] [ID:1]"}}
	prev := getDefaultChatInvoker()
	SetDefaultChatInvoker(inv)
	defer SetDefaultChatInvoker(prev)

	withAgentRunner(t, func(_ context.Context, _ AgentParam) (*schema.Message, error) {
		return &schema.Message{Role: schema.Assistant, Content: "The reimbursement request requires manager approval."}, nil
	})

	state := canvas.NewCanvasState("r1", "t1")
	state.SetRetrievalChunks([]map[string]any{{"id": "0", "content": "policy text"}})
	ctx := runtime.WithState(t.Context(), state)

	c := NewAgentComponent(AgentParam{ModelID: "stub", Cite: true})
	out, err := c.Invoke(ctx, nil, map[string]any{"user_prompt": "q"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	want := "The reimbursement request requires manager approval."
	if got, _ := out["content"].(string); got != want {
		t.Errorf("content=%q, want %q (marker-only grounding must not replace original)", got, want)
	}
	if got := out["grounding_status"]; got == "applied" {
		t.Errorf("grounding_status=%v, want not applied for marker-only response", got)
	}
	if inv.calls != 1 {
		t.Errorf("expected 1 grounding call, got %d", inv.calls)
	}
}
