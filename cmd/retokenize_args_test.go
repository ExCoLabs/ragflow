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

package main

import (
	"io"
	"testing"

	"ragflow/internal/ingestion/retokenize"
)

// --retokenize hands every argument after it to the action, so server options
// such as the config path go before it.
func TestParseArgsRetokenizeTakesTheRestOfTheLine(t *testing.T) {
	args, err := parseArgsFrom([]string{"ragflow_server", "--config", "conf.yaml", "--retokenize", "--kb-id", "kb1", "--dry-run", "--slice", "1", "--slices", "2"})
	if err != nil {
		t.Fatalf("parseArgs error = %v", err)
	}
	if args.Mode == nil || *args.Mode != "retokenize" {
		t.Fatalf("mode = %v, want retokenize", args.Mode)
	}
	if args.ConfigPath == nil || *args.ConfigPath != "conf.yaml" {
		t.Errorf("config path = %v", args.ConfigPath)
	}
	opts, err := retokenize.ParseFlags("retokenize", args.RetokenizeArgs, io.Discard)
	if err != nil || len(opts.DatasetIDs) != 1 || opts.DatasetIDs[0] != "kb1" || !opts.DryRun || opts.Slice != 1 || opts.Slices != 2 {
		t.Errorf("retokenize options = %+v, err = %v", opts, err)
	}

	if _, err := parseArgsFrom([]string{"ragflow_server", "--api", "--retokenize", "--kb-id", "kb1"}); err == nil {
		t.Error("parseArgs(--api --retokenize) error = nil, want error")
	}
	for _, argv := range [][]string{{"--retokenize"}, {"--retokenize", "--kb-id", "kb1", "--config", "conf.yaml"}} {
		args, err := parseArgsFrom(append([]string{"ragflow_server"}, argv...))
		if err != nil {
			t.Fatalf("parseArgs(%v) error = %v", argv, err)
		}
		if _, err := retokenize.ParseFlags("retokenize", args.RetokenizeArgs, io.Discard); err == nil {
			t.Errorf("retokenize options of %v: error = nil, want error", argv)
		}
	}
}
