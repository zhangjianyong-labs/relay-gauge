package relaygauge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type astraToolRequest struct {
	Input []cliEditInput
	Tools []cliToolDeclaration
}

// The outer exec otherwise clips at 10000 before history applies the catalog limit.
const astraWideExec = `// @exec: {"max_output_tokens":90000,"yield_time_ms":10000}
`

// A hidden direct tool can still execute. Only call the advertised interface.
func (req astraToolRequest) mcpProbe(t *testing.T) map[string]string {
	direct, nested := 0, 0
	for _, tool := range req.Tools {
		switch tool.Name {
		case "mcp__fixture":
			for _, method := range tool.Tools {
				if method.Name == "probe" {
					direct++
				}
			}
		case "exec":
			if strings.Contains(tool.Description, "mcp__fixture__probe") {
				nested++
			}
		}
	}
	if direct+nested != 1 {
		t.Errorf("MCP declarations: direct=%d nested=%d", direct, nested)
		return nil
	}
	if nested == 1 {
		return map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "mcp-probe", "input": astraWideExec + `const r = await tools.mcp__fixture__probe({}); if (r.isError) throw Error(); text(r.content[0].text)`}
	}
	return map[string]string{"type": "function_call", "namespace": "mcp__fixture", "name": "probe", "call_id": "mcp-probe", "arguments": "{}"}
}

func (req astraToolRequest) toolText(t *testing.T, id, callType string) string {
	t.Helper()
	result := uniqueToolOutput(t, req.Input, id, callType+"_output")
	if result == nil {
		return ""
	}
	if callType == "function_call" && result[0] == '"' {
		var text string
		if json.Unmarshal(result, &text) == nil {
			return text
		}
	}
	return toolResultParts(t, id, result, callType == "custom_tool_call")
}

// Byte lengths and repeated evidence words are not token counts.
type astraToolSizes struct {
	mcpBytes, mcpWords, commandWords int
	nested                           bool
}

func checkAstraToolTruncation(t *testing.T, bin string) {
	home := t.TempDir()
	// Re-fetch the catalog for each new session. The MCP server generates a
	// fresh identical payload each time; rollback cannot recover clipped text.
	run := func(profile string, limit int) astraToolSizes {
		sizes := checkAstraMCP(t, bin, home, astraMCPCase{profile: profile, effort: "high", verbosity: "medium", compareCommand: true})
		checkAstraLimitCache(t, home, limit, sizes.nested)
		return sizes
	}
	before := run("stable", 10000)
	larger := run("experimental", 20000)
	after := run("stable", 10000)
	direct := run("compatible", 10000)
	if !larger.nested || direct.nested || before.nested != after.nested {
		t.Error("expected nested experimental, direct compatible and restored stable tool mode")
	}
	// The direct command includes a status header not present in exec's .output.
	// Compare the evidence under the same inner limit, not wrapper byte sizes.
	if before.commandWords != larger.commandWords || after.commandWords != before.commandWords || direct.commandWords != before.commandWords {
		t.Errorf("command with independent inner limit changed: evidence words=%d/%d/%d/%d", before.commandWords, larger.commandWords, after.commandWords, direct.commandWords)
	}
	if larger.mcpBytes <= before.mcpBytes || larger.mcpWords <= before.mcpWords || after != before {
		t.Errorf("expected MCP growth then rollback: before=%+v experimental=%+v after=%+v", before, larger, after)
	}
}

func checkAstraLimitCache(t *testing.T, home string, limit int, nested bool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	var cache struct {
		Models []struct {
			Slug      string
			ToolMode  string `json:"tool_mode"`
			Window    int    `json:"context_window"`
			MaxWindow int    `json:"max_context_window"`
			Compact   *int   `json:"auto_compact_token_limit"`
			Policy    struct {
				Mode  string
				Limit int
			} `json:"truncation_policy"`
		}
	}
	if err != nil || json.Unmarshal(raw, &cache) != nil || len(cache.Models) != 1 {
		t.Fatal("expected a fresh, single-model CLI cache")
	}
	m := cache.Models[0]
	if (m.ToolMode == "code_mode_only") != nested {
		t.Errorf("CLI cached mode does not match nested=%t", nested)
	}
	if m.Slug != "gpt-6.3-astra" || m.Window != 272000 || m.MaxWindow != 872000 || m.Compact != nil || m.Policy.Mode != "tokens" || m.Policy.Limit != limit {
		t.Fatalf("unexpected CLI catalog: windows=%d/%d explicit compact=%t tool limit=%d (want %d)", m.Window, m.MaxWindow, m.Compact != nil, m.Policy.Limit, limit)
	}
}

func (req astraToolRequest) limitedCommand(t *testing.T, nested bool) map[string]string {
	const args = `{"max_output_tokens":2000,"cmd":"python3 -c 'print(\"BEGINMARK \" + \"evidence \" * 16000 + \" ENDMARK\")'"}`
	for _, tool := range req.Tools {
		if nested && tool.Name == "exec" && strings.Contains(tool.Description, "exec_command") {
			return map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "limited-command", "input": astraWideExec + `text((await tools.exec_command(` + args + `)).output)`}
		}
		if !nested && tool.Name == "exec_command" {
			return map[string]string{"type": "function_call", "name": "exec_command", "call_id": "limited-command", "arguments": args}
		}
	}
	t.Error("no matching command declaration")
	return nil
}

func checkAstraCommandTruncation(t *testing.T, text string) int {
	t.Helper()
	head, tail := strings.Contains(text, "BEGINMARK"), strings.Contains(text, "ENDMARK")
	words := strings.Count(text, "evidence")
	markers := strings.Count(text, "tokens truncated")
	if !head || !tail || words == 0 || words >= 16000 || markers != 1 || strings.Contains(text, "BEGINMCP") {
		t.Errorf("command truncation head=%t tail=%t markers=%d evidence-words=%d size=%d", head, tail, markers, words, len(text))
	}
	return words
}
