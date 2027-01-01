package standardacp

import acp "github.com/JieWaZi/acp-go-sdk"

// The ACP delivery copy belongs to the observer. Move known aliases in that
// copy, retaining unknown fields and leaving canonical values authoritative.
func normalizeAntigravityTool(update *acp.SessionUpdate) {
	var input, output any
	if call := update.ToolCall; call != nil {
		input, output = call.RawInput, call.RawOutput
	} else if change := update.ToolCallUpdate; change != nil {
		input, output = change.RawInput, change.RawOutput
	}
	if args, ok := input.(map[string]any); ok {
		agyField(args, "command", "CommandLine", "command_line", "commandLine")
		agyField(args, "cwd", "Cwd", "WorkingDirectory", "working_dir", "workingDir")
		if _, hasPath := args["path"]; !hasPath {
			agyField(args, "file_path", "Path", "AbsolutePath", "TargetFile")
		}
		agyField(args, "content", "Content", "CodeContent")
		agyField(args, "url", "Url")
		agyField(args, "query", "Query")
		agyField(args, "pattern", "Pattern")
		agyField(args, "directory", "SearchDirectory", "DirectoryPath")
		agyField(args, "edits", "Edits", "ReplacementChunks")
		// Permission tools also carry Target. Only pair it with a replacement.
		if _, replacing := args["Replacement"]; replacing {
			agyEdit(args)
		} else {
			agyField(args, "old_string", "TargetContent")
			agyField(args, "new_string", "ReplacementContent")
		}
		if edits, ok := args["edits"].([]any); ok {
			for _, entry := range edits {
				if edit, ok := entry.(map[string]any); ok {
					agyEdit(edit)
				}
			}
		}
	}
	if result, ok := output.(map[string]any); ok {
		agyField(result, "stdout", "combinedOutput", "combined_output")
		agyField(result, "exitCode", "exit_code")
	}
}

func agyEdit(edit map[string]any) {
	agyField(edit, "old_string", "Target", "TargetContent")
	agyField(edit, "new_string", "Replacement", "ReplacementContent")
}

func agyField(fields map[string]any, canonical string, aliases ...string) {
	if _, exists := fields[canonical]; exists {
		return
	}
	for _, alias := range aliases {
		if value, ok := fields[alias]; ok && value != nil {
			fields[canonical] = value
			delete(fields, alias)
			return
		}
	}
}
