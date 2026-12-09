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

package component

import (
	"encoding/json"
	"fmt"

	"github.com/cloudwego/eino/schema"

	"ragflow/internal/agent/chat"
	"ragflow/internal/tokenizer"
)

// agentToolMsgFloorTokens keeps a minimal readable slice of every tool result:
// large retrieval payloads share the remaining budget proportionally, but a
// fully emptied tool message would hide from the model that a call happened.
const agentToolMsgFloorTokens = 128

// agentOutputReserve returns the token count held back for the model's own
// completion inside the context window. Providers count input+output against
// the same limit, so the prompt budget must leave room for the answer.
func agentOutputReserve(maxTokens *int) int {
	if maxTokens != nil && *maxTokens > 0 {
		return *maxTokens
	}
	return 8192
}

// fitToolResultMessages bounds the total prompt size by truncating tool-result
// message contents in place-copy, preserving message order, roles and
// tool_call/tool-result pairing. Dropping messages would orphan tool_call ids
// and fail at the provider; truncation only shrinks the oversized retrieval
// payloads that accumulate across ReAct rounds.
//
// budget is the total prompt allowance in tokens (the caller subtracts the
// output reservation). Non-tool messages always keep their full content;
// tool messages split what remains proportionally to their own size, with a
// per-message floor so at least a marker of each result survives.
func fitToolResultMessages(msgs []*schema.Message, budget int) []*schema.Message {
	if budget <= 0 || len(msgs) == 0 {
		return msgs
	}
	fixed := 0
	toolSizes := make([]int, len(msgs))
	for i, m := range msgs {
		if m == nil {
			continue
		}
		tokens := tokenizer.NumTokensFromString(m.Content)
		if m.Role == schema.Tool {
			toolSizes[i] = tokens
			continue
		}
		if len(m.ToolCalls) > 0 {
			if args, err := json.Marshal(m.ToolCalls); err == nil {
				tokens += tokenizer.NumTokensFromString(string(args))
			}
		}
		fixed += tokens
	}
	toolBudget := budget - fixed
	total := fixed
	for _, s := range toolSizes {
		total += s
	}
	if total <= budget {
		return msgs
	}

	out := make([]*schema.Message, len(msgs))
	copy(out, msgs)
	toolCount := 0
	for _, s := range toolSizes {
		if s > 0 {
			toolCount++
		}
	}
	if toolBudget < toolCount*agentToolMsgFloorTokens {
		// The whole allowance cannot even give every tool message the floor:
		// fall back to the floor each so no tool result disappears entirely.
		for i, m := range out {
			if toolSizes[i] > 0 {
				c := *m
				c.Content = truncateToolContent(m.Content, agentToolMsgFloorTokens)
				out[i] = &c
			}
		}
		return out
	}
	// Every tool message first gets the floor; the rest of the budget splits
	// proportional to each message's original size.
	remaining := toolBudget - toolCount*agentToolMsgFloorTokens
	totalSize := 0
	for _, s := range toolSizes {
		totalSize += s
	}
	for i, m := range out {
		if toolSizes[i] == 0 {
			continue
		}
		limit := agentToolMsgFloorTokens
		if totalSize > 0 {
			limit += remaining * toolSizes[i] / totalSize
		}
		c := *m
		c.Content = truncateToolContent(m.Content, limit)
		out[i] = &c
	}
	return out
}

func truncateToolContent(content string, limit int) string {
	if tokenizer.NumTokensFromString(content) <= limit {
		return content
	}
	return tokenizer.TrimContentToTokenLimit(content, limit) + "\n[truncated]"
}

// agentAttachmentFloorTokens keeps the head of every uploaded file (its
// "File: <name>" header and first lines) even when the prompt has no room left.
const agentAttachmentFloorTokens = 256

// agentAttachmentBudget returns the tokens uploaded file texts may take in the
// user message: half of what the context window leaves after the output
// reservation, the prompts and the history. The other half stays for tool
// schemas and tool results; fitToolResultMessages never shrinks the user
// message, so an oversized upload would otherwise fail every round at the
// provider.
func agentAttachmentBudget(p AgentParam, history []schema.Message) int {
	free := chat.ContextFitBudget(p.contextLength) - agentOutputReserve(p.MaxTokens) -
		tokenizer.NumTokensFromString(p.SystemPrompt) - tokenizer.NumTokensFromString(p.UserPrompt)
	for _, m := range history {
		free -= tokenizer.NumTokensFromString(m.Content)
	}
	return max(free/2, 0)
}

// fitAttachmentTexts truncates uploaded file texts to budget tokens in total,
// proportionally to their size, so one long file cannot push the others out.
// A truncated text ends with a note the model is told to pass on, because an
// answer drawn from part of a file must not read as if it covered all of it.
func fitAttachmentTexts(texts []string, budget int) []string {
	sizes := make([]int, len(texts))
	total := 0
	for i, t := range texts {
		sizes[i] = tokenizer.NumTokensFromString(t)
		total += sizes[i]
	}
	if total <= budget {
		return texts
	}
	out := make([]string, len(texts))
	for i, t := range texts {
		limit := max(budget*sizes[i]/total, agentAttachmentFloorTokens)
		if sizes[i] <= limit {
			out[i] = t
			continue
		}
		out[i] = tokenizer.TrimContentToTokenLimit(t, limit) + fmt.Sprintf(
			"\n[ATTACHMENT TRUNCATED: the file is too long for the model context; only the first %d%% of its text is shown above. "+
				"Tell the user that the answer covers only this part of the file.]",
			max(limit*100/sizes[i], 1))
	}
	return out
}
