package main

import "testing"

func TestParseArgsThinkingAndModels(t *testing.T) {
	req, flags, err := parseArgs([]string{"--model", "glm-5.3-flash", "--thinking", "low", "summarize"})
	if err != nil || flags.showHelp || flags.listModels {
		t.Fatalf("unexpected parseArgs result: flags=%+v err=%v", flags, err)
	}
	if req.Model != "glm-5.3-flash" || req.ThinkingLevel != "low" || req.Prompt != "summarize" {
		t.Fatalf("unexpected parsed request: %+v", req)
	}

	req2, _, err := parseArgs([]string{"-t", "auto", "check"})
	if err != nil {
		t.Fatalf("unexpected error for -t: %v", err)
	}
	if req2.ThinkingLevel != "auto" || req2.Prompt != "check" {
		t.Fatalf("unexpected parsed -t request: %+v", req2)
	}

	_, flags3, err := parseArgs([]string{"--models", "--all"})
	if err != nil || !flags3.listModels || !flags3.listAll {
		t.Fatalf("unexpected --models --all parse: flags=%+v err=%v", flags3, err)
	}
}
