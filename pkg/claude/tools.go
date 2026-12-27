package claude

import (
	"encoding/json"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

// toolOwner is the native lineage of a tool, frozen independently of which
// foreground invocation is currently active.
type toolOwner struct {
	// scope binds this tool to its original native invocation.
	scope agentclient.Scope
	// agent is the verified owning task, if any.
	agent string
	// parent is the native tool that launched this sidechain.
	parent string
	// taskGeneration prevents a restarted task from reusing an old permission.
	taskGeneration uint64
}

type toolRecord struct {
	// owner retains the native invocation and child lineage.
	owner toolOwner
	// name is the exact native tool identifier.
	name string
	// operation is a child-local summary, retained for progress and result snapshots.
	operation *acpmeta.SubagentOperation
	// completed fences duplicate native results.
	completed bool
	// other links a different owner with the same native tool ID.
	other *toolRecord
	// launch retains safe labels for Agent and legacy Task dispatches only.
	launch *agentLaunch
}

type taskPhase uint8

const (
	taskUnobserved taskPhase = iota
	taskRunning
	taskEnded
)

// taskRecord folds native run evidence. Its launching scope remains stable
// across foreground completion and native task restarts.
type taskRecord struct {
	// scope is the owning launch invocation.
	scope agentclient.Scope
	// reportScope is an observation-only link from a structured async receipt.
	// It must never authorize a tool or change the native permission owner.
	reportScope agentclient.Scope
	// run is the active opaque provider ID.
	run string
	// retired rejects stale snapshots without ordering opaque IDs.
	retired map[string]bool
	// tool identifies the dispatch tool.
	tool string
	// toolGeneration is the run that first bound this dispatch. Its result has no run ID.
	toolGeneration uint64
	// generation advances on a confirmed restart.
	generation uint64
	// phase guards live permissions and duplicate notifications.
	phase taskPhase
	// listed tracks participation in background snapshots.
	listed bool
	// ambient excludes hidden native maintenance work.
	ambient bool
	// terminalReported fences duplicate task notifications.
	terminalReported bool
	// excluded disqualifies non-agent types even if they have a task ID.
	excluded bool
	// child retains only proven descriptive information and the current status.
	child acpmeta.Subagent
}

func (s *session) nativeTaskLocked(id string) *taskRecord {
	if id == "" || len(id) > 512 {
		return nil
	}
	task := s.nativeTasks[id]
	if task != nil {
		return task
	}
	if len(s.nativeTasks) >= maxRememberedIDs {
		s.taskOwnershipFull = true
		return nil
	}
	task = &taskRecord{generation: 1}
	s.nativeTasks[id] = task
	return task
}

func (s *session) sidechainOwnerLocked(agent string, parent *string) toolOwner {
	var owner toolOwner
	if parent != nil {
		owner.parent = *parent
		if tool := s.findToolLocked(*parent, "", nil); tool != nil {
			if tool.launch != nil && tool.launch.hidden {
				return toolOwner{}
			}
			owner.scope = tool.owner.scope
		}
	}
	if agent == "" {
		return owner
	}
	owner.agent = agent
	task := s.nativeTasks[agent]
	if task != nil && task.reportScope.NativeInvocationID != "" && owner.scope.NativeInvocationID != "" && task.reportScope != owner.scope {
		return toolOwner{}
	}
	// An assistant's parent tool and agent ID can precede task_started.
	if task == nil && owner.scope.NativeInvocationID != "" {
		task = s.nativeTaskLocked(agent)
	}
	if task == nil || task.phase == taskEnded || task.ambient || owner.parent != "" && task.tool != "" && owner.parent != task.tool {
		return toolOwner{}
	}
	if owner.scope.NativeInvocationID != "" && parent != nil {
		// A native child frame is a live edge even before task_started.
		task.phase = taskRunning
	}
	if task.phase != taskRunning {
		return toolOwner{}
	}
	if task.scope.NativeInvocationID == "" {
		task.scope = owner.scope
	}
	if owner.scope.NativeInvocationID != "" && owner.scope.NativeInvocationID != task.scope.NativeInvocationID {
		return toolOwner{}
	}
	owner.scope = task.scope
	if owner.parent == "" {
		owner.parent = task.tool
	}
	owner.taskGeneration = task.generation
	if task.tool == "" {
		task.bindDispatch(owner.parent)
	}
	s.identifyChildLocked(task, agent, "", "", "")
	return owner
}

func (s *session) permissionToolLocked(inv *invocation, req protocol.CanUseToolControlRequest) *toolRecord {
	if inv == nil || inv.terminal || inv.cancelRequested || !s.open || s.closing ||
		req.ToolUseID == "" || req.ToolName == "" || len(req.Input) > maxObservationFrame {
		return nil
	}
	tool := s.findToolLocked(req.ToolUseID, req.AgentID, nil)
	if s.tools[req.ToolUseID] != nil && tool == nil {
		return nil
	}
	if tool != nil {
		if tool.name != req.ToolName || req.AgentID != "" && req.AgentID != tool.owner.agent || !s.liveToolLocked(inv, tool) {
			return nil
		}
		return tool
	}
	owner := toolOwner{scope: inv.scope}
	if req.AgentID != "" {
		owner = s.sidechainOwnerLocked(req.AgentID, nil)
		if owner.scope.NativeInvocationID != inv.scope.NativeInvocationID || owner.taskGeneration > 1 {
			// can_use_tool has no run_id. After a restart, require an
			// observed tool identity before granting a new child request.
			return nil
		}
	} else {
		// Claude can request approval before its tool block is observed.
		// Untagged early requests may bind only to a proven foreground owner
		// without a competing tracked task. Older producers omit agent_id.
		if inv.scope.HostInvocationID == "" || s.background > 0 || s.taskOwnershipFull {
			return nil
		}
		for _, task := range s.nativeTasks {
			if task.phase == taskRunning {
				return nil
			}
		}
	}
	return s.startToolLocked(owner, protocol.ContentBlock{Type: "tool_use", ID: req.ToolUseID, Name: req.ToolName, Input: req.Input})
}

func (s *session) liveToolLocked(inv *invocation, tool *toolRecord) bool {
	if inv == nil || tool == nil || inv != s.current || inv.terminal || inv.cancelRequested || tool.completed ||
		!s.open || s.closing || tool.owner.scope.NativeInvocationID != inv.scope.NativeInvocationID || s.staleParentToolLocked(tool.owner) {
		return false
	}
	if tool.owner.agent != "" {
		task := s.nativeTasks[tool.owner.agent]
		return task != nil && task.phase == taskRunning && task.generation == tool.owner.taskGeneration &&
			task.scope.NativeInvocationID == tool.owner.scope.NativeInvocationID
	}
	return true
}

func (s *session) observeBackgroundLocked(tasks []protocol.BackgroundTask) {
	present := make(map[string]bool, min(len(tasks), maxRememberedIDs))
	untracked := 0
	for _, reported := range tasks {
		task := s.nativeTaskLocked(reported.TaskID)
		if task == nil {
			if !reported.Ambient {
				untracked++
			}
			continue
		}
		// An older entry proves this snapshot predates a newer edge. Do not
		// treat that newer run as absent from a snapshot that could not see it.
		present[reported.TaskID] = true
		if !task.advance(reported.RunID) || task.phase == taskEnded {
			continue
		}
		task.phase = taskRunning
		task.listed = true
		task.ambient = task.ambient || reported.Ambient || reported.SkipTranscript
		s.linkTaskLocked(task, "", reported.ParentTaskID)
		s.identifyChildLocked(task, reported.TaskID, reported.ParentTaskID, reported.TaskType, "")
		if task.visibleChild() && task.child.Status == "" {
			s.emitTaskLocked(task, "running", "", "")
		}
	}
	s.background = untracked
	for id, task := range s.nativeTasks {
		if task.listed && !present[id] {
			task.listed = false
			if task.phase == taskRunning {
				// Absence ends live ownership without proving an outcome.
				// A later task_notification can still report the result.
				task.phase = taskEnded
				s.emitTaskLocked(task, "unknown", "", "")
			}
		}
		if task.listed && task.phase == taskRunning && !task.ambient {
			s.background++
		}
	}
	if s.background > 0 {
		s.fenceLegacyOpeningLocked()
	}
}

func (t *taskRecord) advance(run string) bool {
	if run == "" || run == t.run {
		return true
	}
	if len(run) > 512 || t.retired[run] || len(t.retired) >= 64 {
		return false
	}
	if t.run != "" {
		if t.retired == nil {
			t.retired = make(map[string]bool)
		}
		t.retired[t.run] = true
		t.child.Status = ""
		t.child.RunID = run
		t.generation++
		t.phase = taskUnobserved
		t.listed = false
		t.ambient = false
		t.terminalReported = false
	}
	t.run = run
	return true
}

func (t *taskRecord) bindDispatch(id string) {
	t.tool = id
	t.toolGeneration = t.generation
}

func (s *session) linkTaskLocked(task *taskRecord, toolID, parentID string) {
	if toolID != "" && task.tool == "" {
		task.bindDispatch(toolID)
	}
	if task.scope.NativeInvocationID != "" {
		return
	}
	if tool := s.findToolLocked(task.tool, parentID, nil); tool != nil {
		task.scope = tool.owner.scope
	}
	if task.scope.NativeInvocationID == "" {
		if parent := s.nativeTasks[parentID]; parent != nil {
			task.scope = parent.scope
		}
	}
}

func (s *session) sendToolLocked(owner toolOwner, update acp.SessionUpdate, meta map[string]any) {
	if owner.scope.NativeInvocationID == "" {
		return
	}
	if inv := s.current; inv != nil && inv.scope.NativeInvocationID == owner.scope.NativeInvocationID {
		s.sendTurnLocked(inv, update, meta)
		return
	}
	s.enqueueScopedLocked(nil, owner.scope, acp.SessionNotification{SessionId: s.id, Update: update, Meta: meta})
}

func operationFile(locations []acp.ToolCallLocation) string {
	if len(locations) != 1 {
		return ""
	}
	return acpmeta.SubagentFile(locations[0].Path)
}

// A streamed tool start can have empty input. Publish newly observed file
// metadata on the same operation without starting another ACP tool call.
func (s *session) enrichChildToolLocked(record *toolRecord, input json.RawMessage) {
	if record.completed || record.operation == nil || record.operation.File != "" {
		return
	}
	if file := operationFile(toolLocations(input)); file != "" {
		record.operation.File = file
		if meta := s.childToolMetaLocked(record, nil); meta != nil {
			s.sendToolLocked(record.owner, metaEvent(), meta)
		}
	}
}

func (s *session) startToolLocked(owner toolOwner, block protocol.ContentBlock) *toolRecord {
	if owner.scope.NativeInvocationID == "" || block.ID == "" || len(block.ID) > 512 || block.Name == "" || s.staleParentToolLocked(owner) {
		return nil
	}
	for existing := s.tools[block.ID]; existing != nil; existing = existing.other {
		if existing.owner.agent != owner.agent || existing.owner.taskGeneration != owner.taskGeneration || existing.owner.agent == "" && existing.owner.parent != owner.parent {
			continue
		}
		if existing.owner.scope.NativeInvocationID == owner.scope.NativeInvocationID && existing.name == block.Name && (existing.owner.parent == "" || existing.owner.parent == owner.parent) {
			existing.owner.parent = owner.parent
			existing.captureLaunch(block)
			s.enrichChildToolLocked(existing, block.Input)
		}
		return nil
	}
	if s.toolCount >= maxRememberedIDs {
		return nil
	}
	record := &toolRecord{owner: owner, name: block.Name, other: s.tools[block.ID]}
	record.captureLaunch(block)
	s.toolCount++
	s.tools[block.ID] = record
	locations := toolLocations(block.Input)
	kind := toolKind(block.Name)
	if owner.agent != "" || owner.parent != "" {
		record.operation = &acpmeta.SubagentOperation{ID: block.ID, Kind: string(kind), Status: "running", File: operationFile(locations)}
	}
	meta := map[string]any{"claude.tool": block.Name}
	if owner.parent != "" {
		meta["claude.parent_tool_use_id"] = owner.parent
	}
	if owner.agent != "" {
		meta["claude.task_id"] = owner.agent
	}
	s.sendToolLocked(owner, acp.StartToolCall(acp.ToolCallId(block.ID), block.Name,
		acp.WithStartKind(kind), acp.WithStartStatus(acp.ToolCallStatusInProgress),
		acp.WithStartRawInput(jsonValue(block.Input)), acp.WithStartLocations(locations)), s.childToolMetaLocked(record, meta))
	if block.Name == "TodoWrite" && owner.parent == "" && owner.agent == "" {
		value := decodeOptional[struct {
			Todos []struct {
				Content string
				Status  string
			}
		}](block.Input)
		if value != nil {
			var rows []acp.PlanEntry
			for _, todo := range value.Todos {
				rows = append(rows, acp.PlanEntry{Content: todo.Content, Priority: acp.PlanEntryPriorityMedium, Status: planStatus(todo.Status)})
			}
			s.sendToolLocked(owner, acp.UpdatePlan(rows...), nil)
		}
	}
	return record
}

func (s *session) toolResultsLocked(m *protocol.UserMessage) {
	for _, block := range m.Message.Content {
		if block.Type != "tool_result" {
			continue
		}
		record := s.findToolLocked(block.ToolUseID, "", m.ParentToolUseID)
		if record == nil || record.completed || s.staleParentToolLocked(record.owner) || m.ParentToolUseID != nil && record.owner.parent != *m.ParentToolUseID {
			continue
		}
		record.completed = true
		status := acp.ToolCallStatusCompleted
		if block.IsError {
			status = acp.ToolCallStatusFailed
		}
		var content []acp.ToolCallContent
		if text := decodeOptional[string](block.Content); text != nil {
			content = append(content, acp.ToolContent(acp.TextBlock(*text)))
		} else if parts := decodeOptional[[]protocol.ContentBlock](block.Content); parts != nil {
			for _, part := range *parts {
				if part.Type == "text" {
					content = append(content, acp.ToolContent(acp.TextBlock(part.Text)))
				}
			}
		}
		if record.operation != nil {
			record.operation.Status = string(status)
		}
		meta := s.childToolMetaLocked(record, nil)
		if record.launch != nil {
			s.observeLaunchResultLocked(record, block, m)
		}
		s.sendToolLocked(record.owner, acp.UpdateToolCall(acp.ToolCallId(block.ToolUseID), acp.WithUpdateStatus(status),
			acp.WithUpdateContent(content), acp.WithUpdateRawOutput(jsonValue(firstRaw(m.ToolUseResult, block.Content)))), meta)
	}
}

func (s *session) toolProgressLocked(m *protocol.ToolProgressMessage) {
	record := s.findToolLocked(m.ToolUseID, m.TaskID, m.ParentToolUseID)
	if record == nil && m.TaskID != "" && m.ParentToolUseID == nil {
		// Some progress frames carry the launched task ID on the launcher itself.
		if launch := s.findToolLocked(m.ToolUseID, "", nil); launch != nil && launch.owner.agent == "" {
			record = launch
		}
	}
	if record == nil || record.completed || s.staleParentToolLocked(record.owner) || m.ParentToolUseID != nil && record.owner.parent != *m.ParentToolUseID ||
		m.TaskID != "" && record.owner.agent != "" && record.owner.agent != m.TaskID {
		return
	}
	if record.owner.agent != "" {
		task := s.nativeTasks[record.owner.agent]
		if task == nil || task.phase != taskRunning || task.generation != record.owner.taskGeneration {
			return
		}
	}
	s.sendToolLocked(record.owner, acp.UpdateToolCall(acp.ToolCallId(m.ToolUseID),
		acp.WithUpdateStatus(acp.ToolCallStatusInProgress)), s.childToolMetaLocked(record, nil))
}

func (s *session) taskUpdateLocked(m *protocol.TaskMessage) {
	task := s.nativeTaskLocked(m.TaskID)
	if task == nil {
		return
	}
	// A notification may identify a run, but it cannot start a replacement.
	restarting := task.run != "" && m.RunID != "" && m.RunID != task.run
	if m.Subtype != "task_started" && (restarting || task.generation > 1 && m.RunID == "") {
		return
	}
	state := m.Status
	toolID := m.ToolUseID
	if m.Subtype == "task_updated" {
		var patch struct {
			// Status is the native state after this update.
			Status string `json:"status"`
			// ToolID supplies a late binding to a launch call.
			ToolID string `json:"tool_use_id"`
		}
		if json.Unmarshal(m.Patch, &patch) == nil {
			state = firstString(patch.Status, state)
			toolID = firstString(toolID, patch.ToolID)
		}
	}
	if len(toolID) > 512 {
		return
	}
	prior := firstString(task.tool, task.child.ToolCallID)
	if toolID != "" && prior != "" && prior != toolID {
		launch := s.findToolLocked(toolID, m.ParentTaskID, nil)
		if !restarting || launch == nil || launch.launch == nil || launch.launch.id != "" || !task.advance(m.RunID) {
			return
		}
		// A new, verified dispatch replaces the reporting owner. A background
		// restart with no new tool retains the original invocation.
		task.bindDispatch(toolID)
		task.scope = launch.owner.scope
		task.reportScope = agentclient.Scope{}
		task.child = acpmeta.Subagent{}
		task.excluded = false
	} else if !task.advance(m.RunID) {
		return
	}
	task.ambient = task.ambient || m.Ambient || m.SkipTranscript
	s.linkTaskLocked(task, toolID, m.ParentTaskID)
	s.identifyChildLocked(task, m.TaskID, m.ParentTaskID, m.TaskType, m.SubagentType)
	if m.Backgrounded {
		if tool := s.findToolLocked(task.tool, m.ParentTaskID, nil); tool != nil && tool.launch != nil {
			tool.launch.Background = true
		}
	}
	terminal := state == "completed" || state == "failed" || state == "stopped" || state == "killed"
	if task.phase == taskEnded && (!terminal || m.Subtype != "task_notification" || task.terminalReported) {
		return
	}
	if terminal && m.Subtype == "task_notification" {
		task.terminalReported = true
	}
	status := acp.ToolCallStatusInProgress
	switch state {
	case "completed":
		status = acp.ToolCallStatusCompleted
		task.phase = taskEnded
	case "failed", "stopped", "killed":
		status = acp.ToolCallStatusFailed
		task.phase = taskEnded
	default:
		task.phase = taskRunning
	}
	if !task.ambient && task.phase == taskRunning {
		s.fenceLegacyOpeningLocked()
	}
	if task.visibleChild() {
		if m.Subtype == "task_started" {
			task.child.Task = firstString(shortLabel(m.Description), task.child.Task)
		}
		summary := ""
		if terminal && m.Subtype == "task_notification" {
			summary = m.Summary
		}
		s.emitTaskLocked(task, childStatus(state), m.LastToolName, summary)
		return
	}
	if task.ambient || task.tool == "" {
		return
	}
	update := acp.UpdateToolCall(acp.ToolCallId(task.tool), acp.WithUpdateStatus(status))
	if m.Summary != "" {
		update.ToolCallUpdate.Content = []acp.ToolCallContent{acp.ToolContent(acp.TextBlock(m.Summary))}
	}
	s.sendToolLocked(toolOwner{scope: task.scope, agent: m.TaskID, taskGeneration: task.generation}, update,
		map[string]any{"claude.task_id": m.TaskID})
}
