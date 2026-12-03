package gatemcp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRunProtocolAndValidation(t *testing.T) {
	resultPath := filepath.Join(t.TempDir(), "result.json")
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"submit_gate_result","arguments":{"decision":"human","reason":"ambiguous"}}}`,
		`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"submit_gate_result","arguments":{"decision":"pass","reason":"ok","findings":[{"title":"bad","extra":true}]}}}`,
		`{"jsonrpc":"2.0","id":32,"method":"tools/call","params":{"name":"submit_gate_result","arguments":{"decision":"pass","reason":"ok","reworkTargets":["backend"]}}}`,
		`{"jsonrpc":"2.0","id":33,"method":"tools/call","params":{"name":"submit_gate_result","arguments":{"decision":"pass","reason":"ok","findings":[{"title":"bad-range","path":"a.go","startLine":20,"endLine":10}]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"submit_gate_result","arguments":{"decision":"rework","reason":"test failed","actionRequired":"fix it","findings":[{"severity":"major","title":"failure","evidence":"go test ./...","repository":"backend","path":"internal/api.go","startLine":42,"endLine":45,"suggestedFix":"guard nil pointer"}],"reworkTargets":["backend","frontend"]}}}`,
	}, "\n") + "\n"
	var output bytes.Buffer
	if err := Run(strings.NewReader(input), &output, resultPath); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"agentflow-gate", "submit_gate_result", "actionRequired is required", "finding contains unknown fields", "reworkTargets requires a rework decision", "finding line range is invalid", "Gate result submitted"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, output.String())
		}
	}
	var result gateResult
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Decision != "rework" || result.Reason != "test failed" || len(result.Findings) != 1 || strings.Join(result.ReworkTargets, ",") != "backend,frontend" {
		t.Fatalf("result=%+v", result)
	}
	if f := result.Findings[0]; f.Path != "internal/api.go" || f.StartLine != 42 || f.EndLine != 45 || f.SuggestedFix != "guard nil pointer" {
		t.Fatalf("finding=%+v", f)
	}
}

func TestWriteResultExclusiveAllowsOneSubmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	const writers = 8
	var wg sync.WaitGroup
	wg.Add(writers)
	wins := make(chan struct{}, writers)
	for i := 0; i < writers; i++ {
		go func() {
			defer wg.Done()
			if err := writeResultExclusive(path, gateResult{Decision: "pass", Reason: "ok"}); err == nil {
				wins <- struct{}{}
			}
		}()
	}
	wg.Wait()
	close(wins)
	if got := len(wins); got != 1 {
		t.Fatalf("successful submissions=%d, want 1", got)
	}
}
