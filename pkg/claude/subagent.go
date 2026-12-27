package claude

import (
	"encoding/json"
	"strings"

	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

// Native tool IDs are scoped to an agent and may recur in another run.
// Untagged results and approvals must never pick an arbitrary colliding tool.
func (s *session) findToolLocked(id, agent string, parent *string) *toolRecord {
	var match *toolRecord
	for tool := s.tools[id]; tool != nil; tool = tool.other {
		if agent != "" && tool.owner.agent != agent || parent != nil && tool.owner.parent != *parent {
			continue
		}
		if match != nil {
			return nil
		}
		match = tool
	}
	return match
}

type agentLaunch struct {
	// Name is a short, explicit display label, never the prompt.
	Name string `json:"name"`
	// Description is the native short task description.
	Description string `json:"description"`
	// Role is the requested agent definition.
	Role string `json:"subagent_type"`
	// Model is the launcher's model choice.
	Model string `json:"model"`
	// Background means tool return does not settle this child.
	Background bool `json:"run_in_background"`
	// hidden prevents a private task receipt from appearing as a visible dispatch.
	hidden bool
	// id is set only by an observed tool-to-task association.
	id string
}

func (tool *toolRecord) captureLaunch(block protocol.ContentBlock) {
	if block.Name != "Agent" && block.Name != "Task" {
		return
	}
	if tool.launch == nil {
		tool.launch = &agentLaunch{}
	}
	if len(block.Input) > 0 {
		var launch agentLaunch
		if json.Unmarshal(block.Input, &launch) == nil {
			launch.id = tool.launch.id
			launch.hidden = tool.launch.hidden
			launch.Background = launch.Background || tool.launch.Background
			launch.Name = shortLabel(firstString(launch.Name, launch.Description))
			launch.Description = shortLabel(launch.Description)
			launch.Role = shortLabel(launch.Role)
			launch.Model = shortLabel(launch.Model)
			tool.launch = &launch
		}
	}
}

func shortLabel(label string) string {
	if len(label) > 2048 {
		return ""
	}
	return strings.TrimSpace(label)
}

func (t *taskRecord) visibleChild() bool {
	return !t.ambient && !t.excluded && t.child.ID != "" && (t.scope.NativeInvocationID != "" || t.reportScope.NativeInvocationID != "")
}

func (t *taskRecord) ownsDispatch(id string) bool {
	return t.tool == id && t.toolGeneration == t.generation
}

// Parent-only frames have no task generation. After a restart only a fresh
// dispatch can prove which run owns their activity, results and permissions.
func (s *session) staleParentToolLocked(owner toolOwner) bool {
	if owner.parent == "" || owner.agent != "" {
		return false
	}
	parent := s.findToolLocked(owner.parent, "", nil)
	if parent == nil || parent.launch == nil {
		return false
	}
	task := s.nativeTasks[parent.launch.id]
	return task != nil && task.generation > 1 && !task.ownsDispatch(owner.parent)
}

func (s *session) identifyChildLocked(t *taskRecord, id, parentID, kind, role string) {
	tool := s.findToolLocked(t.tool, parentID, nil)
	if t.ambient || t.excluded {
		if tool != nil && tool.launch != nil && (tool.launch.id == "" || tool.launch.id == id) {
			tool.launch.hidden = true
		}
		return
	}
	switch kind {
	case "", "agent", "local_agent", "remote_agent":
	default:
		t.excluded = true
		return
	}
	if tool != nil {
		if tool.launch == nil || tool.owner.scope.NativeInvocationID != t.scope.NativeInvocationID {
			t.excluded = true
			return
		}
		if tool.launch.id != "" && tool.launch.id != id {
			return
		}
		tool.launch.id = id
		parentID = firstString(tool.owner.agent, parentID)
		t.child.Name = firstString(t.child.Name, tool.launch.Name)
		t.child.Task = firstString(t.child.Task, tool.launch.Description)
		t.child.Model = firstString(t.child.Model, tool.launch.Model)
		role = firstString(role, tool.launch.Role)
	} else if t.child.ID == "" && kind == "" && role == "" {
		return
	}
	if parentID != "" {
		parent := s.nativeTasks[parentID]
		if parentID == id || parent == nil || !parent.visibleChild() || parent.scope.NativeInvocationID != t.scope.NativeInvocationID || t.child.ID != "" && t.child.ParentID != parentID {
			return
		}
		t.child.ParentID = parentID
	}
	if t.scope.NativeInvocationID == "" {
		return
	}
	// An early sidechain frame may already have published this run without a
	// run_id. Keep that key stable, including for its tool results and approvals.
	if t.child.ID == "" {
		t.child.RunID = t.run
	}
	t.child.ID = id
	t.child.Role = firstString(shortLabel(role), t.child.Role)
	t.child.ToolCallID = t.tool
}

func childStatus(native string) string {
	switch native {
	case "completed", "failed", "waiting", "idle":
		return native
	case "stopped", "killed", "cancelled":
		return "cancelled"
	case "pending", "starting":
		return "starting"
	default:
		return "running"
	}
}

func (s *session) emitTaskLocked(t *taskRecord, status, activity, summary string) {
	if !t.visibleChild() {
		return
	}
	t.child.Status = status
	child := t.child
	child.Activity = activity
	if status == "failed" || status == "cancelled" {
		child.Failure = summary
	} else if status == "completed" {
		child.Result = summary
	}
	scope := t.scope
	if t.reportScope.NativeInvocationID != "" {
		scope = t.reportScope
	}
	s.sendToolLocked(toolOwner{scope: scope}, metaEvent(), acpmeta.WithSubagent(nil, child))
}

// The enclosing tool remains available for auditing and permission decisions.
// Its status belongs to the tool, not to the parent agent.
func (s *session) childToolMetaLocked(record *toolRecord, meta map[string]any) map[string]any {
	if record == nil || record.owner.agent == "" && record.owner.parent == "" {
		return meta
	}
	owner := record.owner
	activity := record.name
	if record.operation != nil {
		activity = record.operation.Kind
	}
	task := s.nativeTasks[owner.agent]
	if task == nil && owner.agent == "" {
		if launch := s.findToolLocked(owner.parent, "", nil); launch != nil && launch.launch != nil {
			task = s.nativeTasks[launch.launch.id]
			if task == nil {
				return acpmeta.WithSubagent(meta, acpmeta.Subagent{
					ID: owner.parent, ToolCallID: owner.parent, Name: launch.launch.Name,
					Task: launch.launch.Description, Role: launch.launch.Role, Model: launch.launch.Model,
					Activity: activity, Operation: record.operation, Status: "delegated", ChildTool: true, DelegationOnly: true,
				})
			}
		}
	}
	if task == nil || !task.visibleChild() || owner.taskGeneration != 0 && task.generation != owner.taskGeneration {
		return meta
	}
	child := task.child
	child.Activity = activity
	child.ChildTool = true
	child.Operation = record.operation
	if child.Status == "" {
		child.Status = "running"
	}
	return acpmeta.WithSubagent(meta, child)
}

func (s *session) observeLaunchResultLocked(tool *toolRecord, block protocol.ContentBlock, m *protocol.UserMessage) {
	var result struct {
		// AgentID independently identifies an executed child.
		AgentID string `json:"agentId"`
		// Status distinguishes async launch from a completed foreground run.
		Status string `json:"status"`
		// Model records the effective model, including overrides.
		Model string `json:"resolvedModel"`
		// Content contains the returned blocks, not the task prompt.
		Content []protocol.ContentBlock `json:"content"`
	}
	if len(m.Message.Content) == 1 {
		_ = json.Unmarshal(m.ToolUseResult, &result)
	}
	launch := tool.launch
	if launch.hidden {
		return
	}
	if launch.id != "" && result.AgentID != "" && result.AgentID != launch.id {
		return
	}
	id := firstString(result.AgentID, launch.id)
	child := acpmeta.Subagent{ID: id, ToolCallID: block.ToolUseID, ParentID: tool.owner.agent, Name: launch.Name, Task: launch.Description, Role: launch.Role, Model: launch.Model}
	if id == "" {
		child.ID = block.ToolUseID
		child.DelegationOnly = true
		child.Status = "delegated"
		if block.IsError {
			child.Status = "failed"
		}
	} else {
		if len(id) > 512 {
			return
		}
		if t := s.nativeTasks[id]; t != nil {
			if !t.visibleChild() || !t.ownsDispatch(block.ToolUseID) || t.scope != tool.owner.scope {
				return
			}
			// A completed task patch can precede the original launcher's
			// structured answer. Do not reopen a terminal run.
			if t.phase == taskEnded && (t.child.Status != "completed" || result.Status != "completed" || result.AgentID != id) {
				return
			}
			child = t.child
		}
		if result.Model != "" && result.Model != "<synthetic>" {
			child.Model = result.Model
		}
		switch result.Status {
		case "completed":
			child.Status = "completed"
			var text []string
			for _, part := range result.Content {
				if part.Type == "text" && part.Text != "" {
					text = append(text, part.Text)
				}
			}
			child.Result = strings.Join(text, "\n")
		case "failed", "stopped", "killed":
			child.Status = childStatus(result.Status)
		case "async_launched":
			child.Status = "running"
			if task := s.nativeTaskLocked(id); task != nil && task.child.ID == "" {
				// A result alone routes later observations; it does not grant
				// permission to execute child tools under this invocation.
				task.reportScope = tool.owner.scope
				task.child = child
				launch.id = id
			}
		default:
			if !launch.Background && child.Status == "" {
				child.Status = "unknown"
			}
		}
	}
	s.sendToolLocked(tool.owner, metaEvent(), acpmeta.WithSubagent(nil, child))
}
