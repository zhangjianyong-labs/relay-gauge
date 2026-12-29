package responses

import "strings"

func applyToolCapabilities(entry, fields map[string]any, model string) {
	// 0.180.0 only. A new row in the metadata snapshot is not tool approval.
	var mode, review any
	switch model {
	case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol":
		mode, review = "code_mode_only", true
	case "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-daybreak-blue-latest", "gpt-daybreak-red-latest":
		mode = "code_mode_only"
	case "gpt-5.5": // Direct exec_command and freeform apply_patch.
	default:
		return
	}
	source, _ := fields["model_messages"].(map[string]any)
	template, _ := source["instructions_template"].(string)
	if strings.TrimSpace(template) == "" || fields["shell_type"] != "shell_command" || fields["apply_patch_tool_type"] != "freeform" ||
		fields["tool_mode"] != mode || fields["node_repl_auto_review_required"] != review {
		return
	}
	copyCatalogFields(entry, fields, "shell_type", "apply_patch_tool_type", "tool_mode", "node_repl_auto_review_required")
	copyCatalogMessages(entry, fields, "instructions_template")
	entry["base_instructions"] = template
}
