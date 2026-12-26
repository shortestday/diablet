package main

import "testing"

func TestParseArgsThinking(t *testing.T) {
	req, _, help, err := parseArgs([]string{"--model", "glm-5.3-flash", "--thinking", "low", "summarize"})
	if err != nil || help {
		t.Fatalf("unexpected parseArgs result: help=%v err=%v", help, err)
	}
	if req.Model != "glm-5.3-flash" || req.ThinkingLevel != "low" || req.Prompt != "summarize" {
		t.Fatalf("unexpected parsed request: %+v", req)
	}

	req2, _, _, err := parseArgs([]string{"-t", "auto", "check"})
	if err != nil {
		t.Fatalf("unexpected error for -t: %v", err)
	}
	if req2.ThinkingLevel != "auto" || req2.Prompt != "check" {
		t.Fatalf("unexpected parsed -t request: %+v", req2)
	}
}
