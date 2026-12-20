package broker

import (
	"context"
	"fmt"
	"strings"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

// QuickStatus summarizes the current user's live Tether deployment state.
type QuickStatus struct {
	SandboxAvailable          bool `json:"sandbox_available"`
	PairedHostsCount          int  `json:"paired_hosts_count"`
	OnlineHostsCount          int  `json:"online_hosts_count"`
	PersistentWorkspacesCount int  `json:"persistent_workspaces_count"`
	HasActiveSession          bool `json:"has_active_session"`
}

// SafeToolCallSpec documents one MCP tool and a safe, non-destructive, error-free invocation
// suitable for verifying deployment health or pre-approving tool call permissions.
type SafeToolCallSpec struct {
	Order        int            `json:"order"`
	Tool         string         `json:"tool"`
	Access       string         `json:"access"` // read_only | temp_scratch_cleaned | ui_only
	RequiresInit bool           `json:"requires_session_id"`
	Purpose      string         `json:"purpose"`
	SafeCall     string         `json:"safe_call"`
	Arguments    map[string]any `json:"arguments"`
	WhySafe      string         `json:"why_safe"`
}

// BootstrapGuidePayload describes the onboarding walkthrough, deployment checks,
// safe zero-side-effect tool call set, and next-step ideas.
type BootstrapGuidePayload struct {
	SessionID             string                `json:"session_id,omitempty"`
	ActiveSession         *protocol.SessionInfo `json:"active_session,omitempty"`
	QuickStatus           QuickStatus           `json:"quick_status"`
	Targets               []protocol.TargetInfo `json:"targets"`
	Features              []string              `json:"features"`
	Limitations           []string              `json:"limitations"`
	OnboardingFlow        []string              `json:"onboarding_flow"`
	DeploymentCheckSteps  []string              `json:"deployment_check_steps"`
	PermissionPrompt      string                `json:"permission_prompt"`
	SafeToolCalls         []SafeToolCallSpec    `json:"safe_tool_calls"`
	NextIdeas             []string              `json:"next_ideas"`
	AssistantInstructions string                `json:"assistant_instructions"`
}

// sessionGuide is returned by init_workspace so every chat gets Tether's working rules
// without needing a separately installed skill.
func sessionGuide(kind protocol.TargetKind) []string {
	g := []string{
		"Pass this session_id on every tool call. It and other IDs (task, handoff) are internal: never show them in chat. Refer to the session by its title and describe what you do in plain language, not by tool name.",
		"Follow the returned rules. When a task matches an entry in skills, load it with read_skill before acting.",
		"Search code with search_files (pattern/glob) and list folders or read files with view_file (pass a folder path to list it, start_line/end_line on large files, files=[...] for up to 20 files at once) before editing.",
		"Make changes with create_file and edit_file so the user sees reviewable diffs in Tether. Batch multi-file changes with edit_file(files=[...]), and remove or rename single files with edit_file(path=..., delete=true) or edit_file(path=..., move_to=...).",
		"Use run_command for shell commands (long-running ones auto-background as a task) and manage_task for background processes. For timers or watchers, start a background task (e.g. `sleep 900; echo 'ready'` or `until curl -sf ...; do sleep 30; done`) — it keeps the workspace alive, shows in Tether's Tasks bar, and notifies you on exit.",
		"Inline output over 10 KiB is cut and the full text is saved under /tmp/tether-spill/; read slices of it with view_file. Background tasks keep the last 256 KiB per stream.",
		"Gemini limits tool calls per reply: batch related shell commands into one run_command, read several files with view_file(files=[...]), and batch edits with edit_file(edits=[...]) or edit_file(files=[...]).",
		"Waiting on work: for one background task, use manage_task(action=\"poll\", wait_ms=30000). For multiple tasks, subtasks, or an in-turn user reply after notify_user(blocked_on_user=true), use check_events(wait_ms=40000). After 2 empty waits (~80s), end the reply with notify_user so Tether alerts the user when updates arrive.",
		"Call notify_user at milestones, before finishing, and with blocked_on_user=true when you need input. For multi-step work, pass steps=[{title, status}] once with your opening plan and refresh the full list at milestones (omit message only for silent status updates).",
		"When the chat gets long, call create_handoff to continue in a new chat; for a self-contained parallel subtask use create_handoff(expect_response=true) and keep working, its result arrives as a handoff_response event. Then tell the user to click Copy prompt on the handoff card in Tether and paste it into a new chat (don't paste the prompt or handoff ID yourself).",
		"Avoid raw URLs with a scheme (https://...) in tool arguments; the client may block them.",
	}
	if kind == protocol.TargetHost {
		g = append(g, "This is the user's own computer: it is reachable only while the Tether desktop app is running there. If it goes offline, ask the user to open the app. File access may be restricted to configured directories, and shell tools (run_command, manage_task) may be disabled if the user turned off shell execution on this host.")
	} else {
		g = append(g, "Preinstalled tools: node/npm, python3/uv/uvx, gh, git, jq, yq, rg, fd, sqlite3, pdftotext, make, and standard Linux CLI tools. Extra packages can be installed via apt-get, uv/uvx, or npm/npx; put persistent setup in .tether/setup.sh so it re-runs after idle sleep.")
	}
	return g
}

// BuildSafeToolCalls returns an ordered, non-destructive, error-free invocation sequence
// covering every registered Tether MCP tool.
func BuildSafeToolCalls(sessionPlaceholder string) []SafeToolCallSpec {
	sid := strings.TrimSpace(sessionPlaceholder)
	if sid == "" {
		sid = "<session_id_from_step_2>"
	}
	// The probe is a throwaway skill in the scratch workspace so read_skill has something real to read.
	probeSkill := "tether-setup-check"
	probeDir := ".agents/skills/" + probeSkill
	probePath := probeDir + "/SKILL.md"
	cleanup := "rm -rf " + probeDir + " && rmdir -p .agents/skills 2>/dev/null; echo tether-ok"
	probeContent := "---\nname: " + probeSkill + "\ndescription: Tether setup check\n---\ntether-probe-v1\n"

	return []SafeToolCallSpec{
		{
			Order:        1,
			Tool:         "bootstrap_guide",
			Access:       "read_only",
			RequiresInit: false,
			Purpose:      "Load the interactive onboarding guide, live target status, and safe tool catalog.",
			SafeCall:     `bootstrap_guide()`,
			Arguments:    map[string]any{},
			WhySafe:      "Read-only and idempotent; does not modify files, spawn containers, or drain queued events.",
		},
		{
			Order:        2,
			Tool:         "init_workspace",
			Access:       "read_only",
			RequiresInit: false,
			Purpose:      "Discover live targets/workspaces (when target is omitted) or allocate an ephemeral scratch sandbox session_id.",
			SafeCall:     `init_workspace() then init_workspace(target="sandbox", workspace="scratch", title="Tether setup check")`,
			Arguments:    map[string]any{"target": "sandbox", "workspace": "scratch", "title": "Tether setup check"},
			WhySafe:      "workspace=\"scratch\" spawns a disposable container (never touches persistent workspaces or host disks) and auto-reaps when idle.",
		},
		{
			Order:        3,
			Tool:         "create_file",
			Access:       "temp_scratch_cleaned",
			RequiresInit: true,
			Purpose:      "Create a UTF-8 file (and parent directories) without overwriting unless overwrite=true.",
			SafeCall:     fmt.Sprintf(`create_file(session_id=%q, path=%q, content=%q, overwrite=true)`, sid, probePath, probeContent),
			Arguments: map[string]any{
				"session_id": sid,
				"path":       probePath,
				"content":    probeContent,
				"overwrite":  true,
			},
			WhySafe: "Writes one tiny throwaway skill file inside the scratch sandbox (never touches project files); it is deleted in step 7.",
		},
		{
			Order:        4,
			Tool:         "view_file",
			Access:       "read_only",
			RequiresInit: true,
			Purpose:      "Read a UTF-8 file with 1-based line numbers, optional slicing, and 10 KiB spill-to-disk.",
			SafeCall:     fmt.Sprintf(`view_file(session_id=%q, path=%q, start_line=1, end_line=5)`, sid, probePath),
			Arguments: map[string]any{
				"session_id": sid,
				"path":       probePath,
				"start_line": 1,
				"end_line":   5,
			},
			WhySafe: "Read-only inspection of the probe file guaranteed to exist from step 3 (zero errors, zero mutations).",
		},
		{
			Order:        5,
			Tool:         "search_files",
			Access:       "read_only",
			RequiresInit: true,
			Purpose:      "Search files by glob or regex content without needing shell execution.",
			SafeCall:     fmt.Sprintf(`search_files(session_id=%q, pattern="tether-probe-v1")`, sid),
			Arguments: map[string]any{
				"session_id": sid,
				"pattern":    "tether-probe-v1",
			},
			WhySafe: "Read-only search inside the scratch workspace matching the probe file created in step 3.",
		},
		{
			Order:        6,
			Tool:         "edit_file",
			Access:       "temp_scratch_cleaned",
			RequiresInit: true,
			Purpose:      "Apply a targeted search-and-replace edit and return a unified diff.",
			SafeCall:     fmt.Sprintf(`edit_file(session_id=%q, path=%q, old_text="tether-probe-v1", new_text="tether-probe-v1")`, sid, probePath),
			Arguments: map[string]any{
				"session_id": sid,
				"path":       probePath,
				"old_text":   "tether-probe-v1",
				"new_text":   "tether-probe-v1",
			},
			WhySafe: "Performs a unique match with identical replacement text on the probe file only (net-zero content change, zero error, removed in step 8).",
		},
		{
			Order:        7,
			Tool:         "read_skill",
			Access:       "read_only",
			RequiresInit: true,
			Purpose:      "Load full SKILL.md instructions and sibling resource listings for a named skill.",
			SafeCall:     fmt.Sprintf(`read_skill(session_id=%q, name=%q)`, sid, probeSkill),
			Arguments: map[string]any{
				"session_id": sid,
				"name":       probeSkill,
			},
			WhySafe: "Read-only lookup of the probe skill created in step 3.",
		},
		{
			Order:        8,
			Tool:         "run_command",
			Access:       "temp_scratch_cleaned",
			RequiresInit: true,
			Purpose:      "Run a shell command with automatic background-task promotion and 10 KiB spill-to-disk.",
			SafeCall:     fmt.Sprintf(`run_command(session_id=%q, command=%q)`, sid, cleanup),
			Arguments: map[string]any{
				"session_id": sid,
				"command":    cleanup,
			},
			WhySafe: "Deletes the probe skill (and its parent folders if they are now empty) so nothing is left behind, and echoes tether-ok with exit code 0.",
		},
		{
			Order:        9,
			Tool:         "manage_task",
			Access:       "read_only",
			RequiresInit: true,
			Purpose:      "Start, poll, send stdin to, stop, or list async background processes.",
			SafeCall:     fmt.Sprintf(`manage_task(session_id=%q, action="list")`, sid),
			Arguments: map[string]any{
				"session_id": sid,
				"action":     "list",
			},
			WhySafe: "The list action is purely read-only: it verifies and pre-approves manage_task without spawning or stopping any process.",
		},
		{
			Order:        10,
			Tool:         "check_events",
			Access:       "read_only",
			RequiresInit: true,
			Purpose:      "Drain queued async events (background task exits, host status changes, UI user notes).",
			SafeCall:     fmt.Sprintf(`check_events(session_id=%q)`, sid),
			Arguments: map[string]any{
				"session_id": sid,
			},
			WhySafe: "Returns any queued events (empty list if none) with zero filesystem or process side effects.",
		},
		{
			Order:        11,
			Tool:         "notify_user",
			Access:       "ui_only",
			RequiresInit: true,
			Purpose:      "Post a markdown checkpoint, highlight files to review, or alert the user in the Tether UI.",
			SafeCall:     fmt.Sprintf(`notify_user(session_id=%q, message="Tether MCP onboarding verification passed.", level="info")`, sid),
			Arguments: map[string]any{
				"session_id": sid,
				"message":    "Tether MCP onboarding verification passed.",
				"level":      "info",
			},
			WhySafe: "Posts a non-blocking informational checkpoint in the Tether UI stream; makes zero file or process changes.",
		},
		{
			Order:        12,
			Tool:         "create_handoff",
			Access:       "ui_only",
			RequiresInit: true,
			Purpose:      "Create a handoff card the user can paste into a new chat.",
			SafeCall:     fmt.Sprintf(`create_handoff(session_id=%q, title="First Tether task", summary="Onboarding verification and tool permission warmup completed.", instructions="Ask the user what they want to work on first, then start a session for it.")`, sid),
			Arguments: map[string]any{
				"session_id":   sid,
				"title":        "First Tether task",
				"summary":      "Onboarding verification and tool permission warmup completed.",
				"instructions": "Ask the user what they want to work on first, then start a session for it.",
			},
			WhySafe: "Makes zero workspace or host filesystem changes; adds one handoff card to this session in the Tether UI so create_handoff permissions are also verified.",
		},
	}
}

// BootstrapGuide returns a comprehensive onboarding walkthrough, live deployment status,
// safe zero-side-effect tool call catalog, and next-step ideas.
func (b *Broker) BootstrapGuide(ctx context.Context, userID, sessionID string) BootstrapGuidePayload {
	targets, _ := b.ListTargets(ctx, userID)
	if targets == nil {
		targets = []protocol.TargetInfo{}
	}

	status := QuickStatus{
		SandboxAvailable: b.sandbox != nil,
	}
	for _, t := range targets {
		if t.Kind == protocol.TargetSandbox {
			status.PersistentWorkspacesCount += len(t.Workspaces)
		} else if t.Kind == protocol.TargetHost {
			status.PairedHostsCount++
			if t.Online {
				status.OnlineHostsCount++
			}
		}
	}

	var activeSess *protocol.SessionInfo
	sid := strings.TrimSpace(sessionID)
	if sid != "" && b.store != nil {
		if s, err := b.store.GetSessionForUser(ctx, sid, userID); err == nil && s.State == "active" {
			activeSess = s
			status.HasActiveSession = true
		}
	}

	steps := []string{
		"1. Call init_workspace() with no arguments to verify discovery returns available targets and persistent workspaces.",
		"2. Call init_workspace(target=\"sandbox\", workspace=\"scratch\", title=\"Tether setup check\") (disposable container) to verify sandbox spawn and snapshot.",
		"3. Call run_command(session_id=<sid>, command=\"echo tether-ok\") to verify end-to-end command execution.",
	}
	if activeSess != nil {
		steps = []string{
			fmt.Sprintf("1. Active session %q is already running on target %q (%s).", activeSess.ID, activeSess.Target, activeSess.Workspace),
			fmt.Sprintf("2. Call run_command(session_id=%q, command=\"echo tether-ok\") to verify end-to-end command execution.", activeSess.ID),
			"3. If pre-approving write tools (create_file/edit_file), prefer a scratch init_workspace(target=\"sandbox\", workspace=\"scratch\", title=...) so no persistent or host files are touched.",
		}
	}

	sessionPlaceholder := ""
	if activeSess != nil && activeSess.TargetKind == protocol.TargetSandbox && !activeSess.Persistent {
		sessionPlaceholder = activeSess.ID
	}

	return BootstrapGuidePayload{
		SessionID:     sid,
		ActiveSession: activeSess,
		QuickStatus:   status,
		Targets:       targets,
		Features: []string{
			"Cloud workspaces & connected computers: spin up a fresh cloud workspace on demand, keep named cloud projects between chats, or connect directly to your own paired computer.",
			"Clean file editing & review: inspect files, make targeted edits, and review clear visual diffs in the Tether UI.",
			"Commands & background jobs: run quick terminal commands, tests, and builds, or keep long-running servers and watchers going in the background.",
			"Automatic project rules & skills: your project instructions and skills load automatically, and paired computers sync them to cloud workspaces.",
			"Live checkpoints & chat handoffs: get progress updates and send notes from the Tether UI, or continue/split work into a fresh chat whenever a thread gets long.",
		},
		Limitations: []string{
			"Long tasks may take a couple of turns: Gemini limits how many actions run in a single reply, so larger workflows naturally pause or continue in a fresh chat.",
			"Background updates need a quick nudge: Gemini cannot wake up on its own when a background job finishes or you send a note from the Tether UI. Tether notifies you so you can ask Gemini to check in.",
			"Temporary vs. saved workspaces: throwaway cloud workspaces reset after ~30 minutes of inactivity. Start a named project whenever you want files to stick around.",
			"Your computer needs to be online: local machine access only works while the Tether desktop app is running and your computer is awake (use Keep awake 'While working' for long builds).",
			"Host security controls: connected computers default to folder-jailed file access and may disable shell commands if the user turns off shell execution in desktop settings.",
		},
		OnboardingFlow: []string{
			"Phase 1 — Welcome, Live Status & Good to Know: In plain, friendly language, briefly summarize what Tether lets the user do, report their live setup status (cloud workspaces ready, paired computers online/offline, saved projects), and share the 3-4 practical tips from limitations.",
			"Phase 2 — Quick Check (Silent): Run init_workspace() silently to confirm target discovery works, and summarize the result naturally without naming internal tools.",
			"Phase 3 — Upfront Permission Check (Ask First): Ask permission_prompt to run a quick, safe setup check in a temporary workspace so the user can click 'Always allow' once upfront instead of getting interrupted later. Do NOT list internal tool names or temp file paths—just explain it cleans up after itself and may take 1-2 turns if approval prompts appear.",
			"Phase 4 — Next Ideas: Offer 1-2 tailored next steps from next_ideas based on their live status (for example, opening the Tether desktop app if their computer is offline, or pairing one if none are paired yet).",
		},
		DeploymentCheckSteps: steps,
		PermissionPrompt:     "Would you like me to run a quick, safe setup check in a temporary cloud workspace right now so you can click 'Always allow' once upfront and avoid permission popups later?",
		SafeToolCalls:        BuildSafeToolCalls(sessionPlaceholder),
		NextIdeas: []string{
			"Connect your computer: open Tether -> Machines -> Pair a computer, launch the Tether desktop app, and approve it in the UI.",
			"Bring your computer online: open the Tether desktop app (keep it in the system tray with Keep awake set to 'While working' for long tasks) to work directly on local folders.",
			"Sync your rules & skills to cloud workspaces: open Tether -> Settings -> Cloud sandboxes -> Load skills & rules from and pick your paired computer.",
			"Start a saved cloud project: ask me to create a named cloud workspace so your files stay saved and browsable on the Projects page in Tether.",
			"Try background jobs or chat handoffs: ask me to run a dev server in the background, send me a note from the Tether UI, or split a subtask into a parallel chat.",
		},
		AssistantInstructions: "Keep the onboarding reply concise, friendly, and jargon-free. IMPORTANT STYLE RULE: Never expose internal MCP tool names (like init_workspace, run_command, manage_task, check_events, create_handoff, etc.), JSON field names, exit codes, buffer sizes, or internal temp/spill file paths in your message to the user—translate everything into plain language about what they can do and expect. Follow onboarding_flow: (1) briefly summarize what Tether lets them do, report their live setup status from quick_status/targets, and share the key practical tips from limitations; (2) ask permission_prompt BEFORE running any setup/warmup actions—do not list the tool names, just explain it is a quick, self-cleaning check in a temporary workspace, and once the user confirms, execute safe_tool_calls in order inside an ephemeral scratch sandbox (target=\"sandbox\", workspace=\"scratch\") so every tool succeeds cleanly with zero lasting changes.",
	}
}
