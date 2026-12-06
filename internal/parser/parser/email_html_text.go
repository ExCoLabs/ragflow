//
// Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package parser

import (
	"bytes"
	"strings"

	"golang.org/x/net/html"
)

// htmlBodyToText flattens an email HTML body to its visible text. Unlike the
// structured HTML parser (which keeps table markup for the dedicated HTML
// chunk method), email bodies use tables for layout, so this walker descends
// into tables and emits cell text instead. <head>/<script>/<style> subtrees
// are skipped; whitespace folding is shared with the standalone HTML parser
// via leafWriter.
func htmlBodyToText(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return body
	}
	var b bytes.Buffer
	w := &leafWriter{b: &b, lineStart: true}
	walkHTMLBodyText(doc, w)
	return strings.TrimSpace(b.String())
}

// isEmailBlockTag reports whether tag delimits a line in flattened email
// body text: the standard block tags plus table tags, since email uses
// tables for layout and their cells/rows must not fuse either.
func isEmailBlockTag(tag string) bool {
	return isBlockTag(tag) || tag == "table" || tag == "td" || tag == "th"
}

func walkHTMLBodyText(n *html.Node, w *leafWriter) {
	switch n.Type {
	case html.TextNode:
		w.writeText(n.Data)
	case html.DocumentNode:
		// html.Parse always wraps the fragment in a Document node holding an
		// <html><body> skeleton; the walker relies on descending through those
		// transparent containers (head/script/style subtrees are skipped by the
		// ElementNode case), so without descending here the whole body would
		// be dropped.
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walkHTMLBodyText(child, w)
		}
	case html.ElementNode:
		switch n.Data {
		case "head", "script", "style", "noscript":
			return
		case "br":
			w.hardBreak()
			return
		}
		// A nested block starts on a new line when text already precedes
		// it, so outer text and inner block text stay separate
		// ("<div>a<p>b</p></div>" flattens to "a\nb", not "ab").
		if isEmailBlockTag(n.Data) && w.b.Len() > 0 && !w.endsNL {
			w.hardBreak()
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walkHTMLBodyText(child, w)
		}
		// Block-level tags and table cells/rows end the current line so
		// adjacent block/cell text does not fuse together.
		if isEmailBlockTag(n.Data) && w.b.Len() > 0 && !w.endsNL {
			w.hardBreak()
		}
	}
}
