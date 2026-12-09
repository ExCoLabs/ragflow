package component

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"ragflow/internal/agent/runtime"
	"ragflow/internal/tokenizer"
)

func bigText(tokens int) string {
	// ~1 token per word for the cl100k counter used by NumTokensFromString.
	return strings.Repeat("word ", tokens)
}

func totalTokens(msgs []*schema.Message) int {
	sum := 0
	for _, m := range msgs {
		if m != nil {
			sum += tokenizer.NumTokensFromString(m.Content)
		}
	}
	return sum
}

func TestFitToolResultMessages_NoTrimWhenUnderBudget(t *testing.T) {
	msgs := []*schema.Message{
		{Role: schema.System, Content: "sys"},
		{Role: schema.User, Content: "q"},
		{Role: schema.Tool, Content: "small result", ToolCallID: "t1"},
	}
	out := fitToolResultMessages(msgs, 10000)
	if out[2].Content != "small result" {
		t.Fatalf("unexpected trim: %q", out[2].Content)
	}
}

func TestFitToolResultMessages_TrimsToolsProportionally(t *testing.T) {
	msgs := []*schema.Message{
		{Role: schema.System, Content: bigText(100)},
		{Role: schema.User, Content: "question"},
		{Role: schema.Assistant, Content: "", ToolCalls: []schema.ToolCall{{ID: "t1"}, {ID: "t2"}}},
		{Role: schema.Tool, Content: bigText(3000), ToolCallID: "t1"},
		{Role: schema.Tool, Content: bigText(1000), ToolCallID: "t2"},
	}
	budget := 2000
	out := fitToolResultMessages(msgs, budget)
	if len(out) != len(msgs) {
		t.Fatalf("messages dropped: %d", len(out))
	}
	if out[3].ToolCallID != "t1" || out[4].ToolCallID != "t2" {
		t.Fatal("tool_call pairing broken")
	}
	if got := totalTokens(out); got > budget+16 { // +margin for the [truncated] marker
		t.Fatalf("over budget: %d > %d", got, budget)
	}
	big := tokenizer.NumTokensFromString(out[3].Content)
	small := tokenizer.NumTokensFromString(out[4].Content)
	if big <= small {
		t.Fatalf("expected proportional split, big=%d small=%d", big, small)
	}
	if !strings.Contains(out[3].Content, "[truncated]") {
		t.Fatal("missing truncation marker")
	}
}

func TestFitToolResultMessages_FloorWhenBudgetTiny(t *testing.T) {
	msgs := []*schema.Message{
		{Role: schema.User, Content: bigText(1500)},
		{Role: schema.Tool, Content: bigText(3000), ToolCallID: "t1"},
		{Role: schema.Tool, Content: bigText(2000), ToolCallID: "t2"},
	}
	out := fitToolResultMessages(msgs, 1600)
	for i := 1; i <= 2; i++ {
		got := tokenizer.NumTokensFromString(out[i].Content)
		if got == 0 || got > agentToolMsgFloorTokens+16 {
			t.Fatalf("tool %d expected <= floor+marker, got %d", i, got)
		}
		if !strings.HasSuffix(out[i].Content, "[truncated]") {
			t.Fatalf("tool %d not truncated", i)
		}
	}
}

func TestFitToolResultMessages_DisabledBudget(t *testing.T) {
	msgs := []*schema.Message{{Role: schema.Tool, Content: bigText(3000), ToolCallID: "t1"}}
	out := fitToolResultMessages(msgs, 0)
	if out[0].Content != msgs[0].Content {
		t.Fatal("budget<=0 must not trim")
	}
}

func TestFitAttachmentTexts_KeepsTextsUnderBudget(t *testing.T) {
	texts := []string{"File: a.txt\nshort", "File: b.txt\nalso short"}
	out := fitAttachmentTexts(texts, 1000)
	if out[0] != texts[0] || out[1] != texts[1] {
		t.Fatalf("unexpected trim: %q", out)
	}
}

func TestFitAttachmentTexts_TruncatesProportionallyWithNotice(t *testing.T) {
	texts := []string{"File: may.pdf\n" + bigText(3000), "File: september.pdf\n" + bigText(6000), "File: note.txt\nshort"}
	budget := 3000
	out := fitAttachmentTexts(texts, budget)

	total := 0
	for _, s := range out {
		total += tokenizer.NumTokensFromString(s)
	}
	if total > budget+agentAttachmentFloorTokens+2*64 { // the floor of the short file and two notices
		t.Fatalf("over budget: %d > %d", total, budget)
	}
	for i, name := range []string{"File: may.pdf", "File: september.pdf"} {
		if !strings.HasPrefix(out[i], name) {
			t.Fatalf("file %d lost its header: %q", i, out[i][:40])
		}
		if !strings.Contains(out[i], "ATTACHMENT TRUNCATED") {
			t.Fatalf("file %d has no truncation notice", i)
		}
	}
	if tokenizer.NumTokensFromString(out[1]) <= tokenizer.NumTokensFromString(out[0]) {
		t.Fatal("expected the longer file to keep more text")
	}
	if out[2] != texts[2] {
		t.Fatalf("short file must stay whole: %q", out[2])
	}
}

func TestBuildAgentInputMessages_FitsUploadedFilesToContext(t *testing.T) {
	state := runtime.NewCanvasState("run-agent-big-upload", "task-agent-big-upload")
	state.Sys["files"] = []string{"File: may.pdf\n" + bigText(40000), "File: september.pdf\n" + bigText(60000)}
	ctx := runtime.WithState(t.Context(), state)
	maxTokens := 4096
	p := AgentParam{UserPrompt: "compare these two files", SystemPrompt: bigText(2000), contextLength: 32768}
	p.MaxTokens = &maxTokens

	messages := buildAgentInputMessages(ctx, p)
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1", len(messages))
	}
	content := messages[0].Content
	if !strings.HasPrefix(content, "compare these two files") {
		t.Fatalf("question lost: %q", content[:60])
	}
	if !strings.Contains(content, "File: may.pdf") || !strings.Contains(content, "File: september.pdf") {
		t.Fatal("both files must stay present")
	}
	used := tokenizer.NumTokensFromString(content) + tokenizer.NumTokensFromString(p.SystemPrompt) + maxTokens
	if used > 32768*3/4 {
		t.Fatalf("prompt leaves no room for tools: %d of 32768 tokens", used)
	}
}

func TestBuildAgentInputMessages_UnknownContextKeepsUploadsWhole(t *testing.T) {
	state := runtime.NewCanvasState("run-agent-upload-noctx", "task-agent-upload-noctx")
	file := "File: big.txt\n" + bigText(20000)
	state.Sys["files"] = []string{file}
	messages := buildAgentInputMessages(runtime.WithState(t.Context(), state), AgentParam{UserPrompt: "q"})
	if messages[0].Content != "q\n\n"+file {
		t.Fatal("upload changed although the context window is unknown")
	}
}
