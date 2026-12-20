package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func (h *Handler) executeTool(ctx context.Context, user *store.User, name string, args json.RawMessage) (*callToolResult, string, *rpcError) {
	switch name {
	case "init_workspace":
		var in struct {
			Target    string `json:"target"`
			Workspace string `json:"workspace"`
			Title     string `json:"title"`
			Handoff   string `json:"handoff"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for init_workspace: " + err.Error()), "", nil
		}
		res, err := h.broker.InitWorkspace(ctx, user, in.Target, in.Workspace, in.Title, in.Handoff)
		if err != nil {
			var targetErr *broker.TargetUnavailableError
			if errors.As(err, &targetErr) {
				payload, _ := json.MarshalIndent(map[string]any{
					"error":   targetErr.Error(),
					"target":  targetErr.Target,
					"reason":  targetErr.Reason,
					"targets": targetErr.Targets,
				}, "", "  ")
				return &callToolResult{
					Content: []toolContent{{Type: "text", Text: string(payload)}},
					IsError: true,
				}, "", nil
			}
			return toolError(err.Error()), "", nil
		}
		if res.Discovery != nil {
			return toolJSON(res.Discovery), "", nil
		}
		return toolJSON(res.Snapshot), res.Snapshot.SessionID, nil

	case "view_file":
		var in struct {
			protocol.ViewFileParams
			Files []protocol.ViewFileParams `json:"files"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for view_file: " + err.Error()), in.SessionID, nil
		}
		if len(in.Files) > 0 {
			return h.viewFiles(ctx, user.ID, in.SessionID, in.Files), in.SessionID, nil
		}
		out, img, err := h.broker.ViewFile(ctx, user.ID, in.ViewFileParams)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		if img != nil {
			return toolImage(out, img), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "search_files":
		var in protocol.SearchFilesParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for search_files: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.SearchFiles(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "create_file":
		var in protocol.CreateFileParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for create_file: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.CreateFile(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "edit_file":
		var in protocol.EditFileParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for edit_file: " + err.Error()), in.SessionID, nil
		}
		out, uiOut, err := h.broker.EditFileDetailed(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		res := toolText(out)
		if uiOut != "" {
			res.logOutput = uiOut
		}
		return res, in.SessionID, nil

	case "run_command":
		var in protocol.RunCommandParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for run_command: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.RunCommand(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "manage_task":
		var in protocol.ManageTaskParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for manage_task: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.ManageTask(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "check_events":
		var in protocol.CheckEventsParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for check_events: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.CheckEvents(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "read_skill":
		var in protocol.ReadSkillParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for read_skill: " + err.Error()), in.SessionID, nil
		}
		out, err := h.broker.ReadSkill(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolText(out), in.SessionID, nil

	case "notify_user":
		var in protocol.NotifyUserParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for notify_user: " + err.Error()), in.SessionID, nil
		}
		notif, err := h.broker.NotifyUser(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolJSON(notif), in.SessionID, nil

	case "create_handoff":
		var in protocol.CreateHandoffParams
		if err := json.Unmarshal(args, &in); err != nil {
			return toolError("invalid arguments for create_handoff: " + err.Error()), in.SessionID, nil
		}
		card, err := h.broker.CreateHandoff(ctx, user.ID, in)
		if err != nil {
			return toolError(err.Error()), in.SessionID, nil
		}
		return toolJSON(card), in.SessionID, nil

	case "bootstrap_guide":
		var in struct {
			SessionID string `json:"session_id"`
		}
		if len(args) > 0 && string(args) != "{}" {
			if err := json.Unmarshal(args, &in); err != nil {
				return toolError("invalid arguments for bootstrap_guide: " + err.Error()), "", nil
			}
		}
		guide := h.broker.BootstrapGuide(ctx, user.ID, in.SessionID)
		resolved := ""
		if guide.ActiveSession != nil {
			resolved = guide.ActiveSession.ID
		}
		return toolJSON(guide), resolved, nil

	default:
		return nil, "", &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", name)}
	}
}

const maxViewFiles = 20

// viewFiles reads each file in turn: all text goes into Content[0] (so the tool log keeps it), images follow.
// ponytail: sequential reads, run them concurrently if large batches get slow.
func (h *Handler) viewFiles(ctx context.Context, userID, sessionID string, files []protocol.ViewFileParams) *callToolResult {
	if len(files) > maxViewFiles {
		return toolError(fmt.Sprintf("view_file accepts at most %d files per call, got %d", maxViewFiles, len(files)))
	}
	texts := make([]string, 0, len(files))
	var images []toolContent
	failed := 0
	for _, f := range files {
		f.SessionID = sessionID
		out, img, err := h.broker.ViewFile(ctx, userID, f)
		if err != nil {
			failed++
			out = fmt.Sprintf("Error reading %s: %v", f.Path, err)
		}
		texts = append(texts, out)
		if img != nil {
			images = append(images, toolImage(out, img).Content[1])
		}
	}
	res := toolText(strings.Join(texts, "\n\n"))
	res.Content = append(res.Content, images...)
	res.IsError = failed == len(files)
	return res
}

func registeredTools() []toolDef {
	return []toolDef{
		{
			Name:        "init_workspace",
			Description: "Discover available targets and known persistent workspaces per target (when target is omitted), allocate a session_id on a target ('sandbox' or a paired host), or claim a handoff (handoff=...). Returns the workspace/git snapshot, rules, 1-line skill index, a guide with the working rules for this session (follow it), and for a handoff its instructions.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Target ID or name ('sandbox' or a paired host). Omit to list live targets and available workspaces.",
					},
					"workspace": map[string]any{
						"type":        "string",
						"description": "For 'sandbox': the project to work in (e.g. 'my-project'); its files under /workspace are kept between sessions. Omit to create a new saved workspace named after the title, or pass 'scratch' for a temporary sandbox whose files are deleted after 30 idle minutes. For a paired host: a folder path or known workspace name.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Required when starting a session: a short task title (3-6 words) shown to the user, e.g. 'Fix login redirect'. Optional with handoff (defaults to the handoff title).",
					},
					"handoff": map[string]any{
						"type":        "string",
						"description": "Handoff ID from a pasted prompt (e.g. 'hof_ab12cd34ef56'). Opens the session on the parent's machine and workspace (target/workspace are ignored) and returns the handoff instructions to follow.",
					},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "view_file",
			Description: "Read a UTF-8 text file (with 1-based line numbers, optional line slicing, negative start_line tailing, and 10 KiB spill-to-disk), list a directory (1-level listing when path is a folder), view an image (PNG, JPEG, GIF, WebP up to 2 MiB, returned natively), or extract a document (PDF, DOCX, XLSX/XLSM, extracted as text/Markdown). Pass files to read up to 20 files in one call.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"path":       map[string]any{"type": "string", "description": "Relative or absolute file or directory path (single-item mode)."},
					"start_line": map[string]any{"type": "integer", "description": "1-based start line (default 1; negative values tail the last N lines)."},
					"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line (default start_line + 299)."},
					"files": map[string]any{
						"type":        "array",
						"maxItems":    maxViewFiles,
						"description": "Files to read in one call (alternative to path/start_line/end_line). A file that fails is reported inline without failing the rest.",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"path"},
							"properties": map[string]any{
								"path":       map[string]any{"type": "string", "description": "Relative or absolute file or directory path."},
								"start_line": map[string]any{"type": "integer", "description": "1-based start line (default 1; negative values tail the last N lines)."},
								"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line (default start_line + 299)."},
							},
						},
					},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		{
			Name:        "search_files",
			Description: "Read-only file search by glob pattern and/or RE2 regex content grep (use (?i) for case-insensitive matching). Returns 'path:line: content' matches when pattern is set, or matching relative file paths when omitted. Works even when shell execution is disabled, skips binary files and heavy build/VCS folders by default, and spills output over 10 KiB.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id"},
				"properties": map[string]any{
					"session_id":  map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"path":        map[string]any{"type": "string", "description": "Directory or file to search (defaults to workspace root)."},
					"pattern":     map[string]any{"type": "string", "description": "Optional RE2 regex to grep inside text files (use (?i) for case-insensitive). Omit to list matching file paths."},
					"glob":        map[string]any{"type": "string", "description": "Optional glob filter matched relative to path (e.g. '**/*.go', '*.ts', 'src/**/*.tsx')."},
					"max_results": map[string]any{"type": "integer", "description": "Max matches or file paths to return (default 100, max 500)."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		{
			Name:        "create_file",
			Description: "Create a new UTF-8 file (and parent directories). Refuses to overwrite an existing file unless overwrite=true.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id", "path", "content"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"path":       map[string]any{"type": "string", "description": "Relative or absolute file path."},
					"content":    map[string]any{"type": "string", "description": "Full UTF-8 file content."},
					"overwrite":  map[string]any{"type": "boolean", "description": "Set true to overwrite an existing file (default false)."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "edit_file",
			Description: "Apply targeted search-and-replace edits to one or up to 20 files (via files=[...]), or delete / move a single regular file (delete=true or move_to=...), returning unified diffs. All edits in a batch are validated before writing.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id"},
				"properties": map[string]any{
					"session_id":  map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"path":        map[string]any{"type": "string", "description": "Relative or absolute file path (single-file mode)."},
					"old_text":    map[string]any{"type": "string", "description": "Exact text to replace (single-edit mode)."},
					"new_text":    map[string]any{"type": "string", "description": "Replacement text (single-edit mode)."},
					"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring a unique match."},
					"delete":      map[string]any{"type": "boolean", "description": "Delete a single regular file (mutually exclusive with edits and move_to; never deletes directories)."},
					"move_to":     map[string]any{"type": "string", "description": "Move/rename a single regular file to this destination path (mutually exclusive with edits and delete; refuses to overwrite an existing file)."},
					"edits": map[string]any{
						"type":        "array",
						"description": "Ordered list of edits applied sequentially (alternative to old_text/new_text).",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"old_text", "new_text"},
							"properties": map[string]any{
								"old_text":    map[string]any{"type": "string", "description": "Exact text to replace."},
								"new_text":    map[string]any{"type": "string", "description": "Replacement text."},
								"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring a unique match."},
							},
						},
					},
					"files": map[string]any{
						"type":        "array",
						"maxItems":    20,
						"description": "Batch edits/deletes/moves across up to 20 distinct files in one call (validated together before writing).",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"path"},
							"properties": map[string]any{
								"path":        map[string]any{"type": "string", "description": "Relative or absolute file path."},
								"old_text":    map[string]any{"type": "string", "description": "Exact text to replace."},
								"new_text":    map[string]any{"type": "string", "description": "Replacement text."},
								"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences."},
								"delete":      map[string]any{"type": "boolean", "description": "Delete this single regular file."},
								"move_to":     map[string]any{"type": "string", "description": "Move/rename this single regular file."},
								"edits": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type":     "object",
										"required": []string{"old_text", "new_text"},
										"properties": map[string]any{
											"old_text":    map[string]any{"type": "string"},
											"new_text":    map[string]any{"type": "string"},
											"replace_all": map[string]any{"type": "boolean"},
										},
									},
								},
							},
						},
					},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "run_command",
			Description: "Run a shell command (e.g., ls, rg, find, git, tests) with 10 KiB spill-to-disk. Long-running commands auto-promote to a background task.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id", "command"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"command":    map[string]any{"type": "string", "description": "Shell command to execute."},
					"cwd":        map[string]any{"type": "string", "description": "Optional working directory (relative to workspace or absolute)."},
					"timeout":    map[string]any{"type": "integer", "description": "Seconds to wait before backgrounding (default 30, max 45)."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false, OpenWorldHint: true},
		},
		{
			Name:        "manage_task",
			Description: "Run and manage async background processes (start | poll | send_input | stop | list) backed by ring-buffered stdout/stderr.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id", "action"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"action":     map[string]any{"type": "string", "enum": []string{"start", "poll", "send_input", "stop", "list"}, "description": "Lifecycle action to perform."},
					"task_id":    map[string]any{"type": "string", "description": "Task ID (required for poll, send_input, stop)."},
					"command":    map[string]any{"type": "string", "description": "Shell command to launch (required for start)."},
					"cwd":        map[string]any{"type": "string", "description": "Optional working directory (for start)."},
					"input":      map[string]any{"type": "string", "description": "Text to write to task stdin (for send_input; include \\n to submit a line)."},
					"tail_bytes": map[string]any{"type": "integer", "description": "Max bytes of stdout/stderr tail to return on poll (default 8192)."},
					"wait_ms":    map[string]any{"type": "integer", "description": "For send_input or poll: wait up to this many ms (max 30000) for new output or exit. send_input returns only output produced after the input; poll returns the usual tail."},
					"idle_ms":    map[string]any{"type": "integer", "description": "With wait_ms: return early once output is quiet for this many ms (default 500)."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: true},
		},
		{
			Name:        "check_events",
			Description: "Drain and return queued async events for the session (background task exits, subtask handoff responses, file reverts, host status changes, user notes). Pass wait_ms (up to 40000) to long-poll for upcoming events or an in-turn user reply.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"wait_ms":    map[string]any{"type": "integer", "description": "Wait up to this many ms (max 40000) for at least one event to arrive before returning."},
					"idle_ms":    map[string]any{"type": "integer", "description": "With wait_ms: coalesce bursty events for this many ms after the first arrives (default 500)."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "read_skill",
			Description: "Load the full SKILL.md for a named skill and list its sibling resource files.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id", "name"},
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"name":       map[string]any{"type": "string", "description": "Skill name from the init_workspace skill index."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		{
			Name:        "notify_user",
			Description: "Post a summary checkpoint, update the pinned plan checklist (steps), highlight files to review, or send a browser/desktop alert to the Tether UI (call before wrapping up a task or when user input is needed). Also drains any piggybacked user notes.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id"},
				"properties": map[string]any{
					"session_id":      map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"message":         map[string]any{"type": "string", "description": "Markdown summary or status update to display in the Tether UI. Required when blocked_on_user=true or level is 'done'/'attention'; may be omitted only for silent info-level steps updates."},
					"level":           map[string]any{"type": "string", "enum": []string{"info", "done", "attention"}, "description": "Notification severity (default 'info', or 'attention' if blocked_on_user is true)."},
					"paths_to_review": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of modified/created file paths to highlight in the Review bar."},
					"blocked_on_user": map[string]any{"type": "boolean", "description": "Set true when waiting on user input or approval."},
					"steps": map[string]any{
						"type":        "array",
						"maxItems":    protocol.MaxPlanSteps,
						"description": "Full ordered plan checklist (up to 12 items) pinned above the composer in Tether. Always send the full list when updating.",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"title", "status"},
							"properties": map[string]any{
								"title":  map[string]any{"type": "string", "description": "Short imperative step title (2-6 words)."},
								"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "done", "skipped"}},
							},
						},
					},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "create_handoff",
			Description: "Hand work to a new chat. The user pastes a one-line prompt into a new chat, which claims the handoff with init_workspace(handoff=...) on this session's machine and workspace and receives your instructions. Without expect_response it is a continuation (compaction): this session ends when the handoff is claimed. With expect_response=true it is a subtask: this session keeps running and the subtask's result arrives later as a queued event (handoff_response).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_id", "title", "summary", "instructions"},
				"properties": map[string]any{
					"session_id":      map[string]any{"type": "string", "description": "Active session_id from init_workspace."},
					"title":           map[string]any{"type": "string", "description": "Short title (3-6 words); also becomes the new session's title."},
					"summary":         map[string]any{"type": "string", "description": "Concise summary of completed work and current state."},
					"instructions":    map[string]any{"type": "string", "description": "Self-contained instructions for the new chat: goal, relevant files, constraints, and what done looks like."},
					"expect_response": map[string]any{"type": "boolean", "description": "true for a subtask that reports its result back to this session; false (default) for a continuation that replaces this chat."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false},
		},
		{
			Name:        "bootstrap_guide",
			Description: "Interactive post-install and onboarding guide: returns live Tether deployment status, features, and an ordered set of safe, error-free, zero-side-effect calls covering every tool for verification and upfront permission approval.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Optional active session_id to include in the deployment status."},
				},
			},
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
	}
}
