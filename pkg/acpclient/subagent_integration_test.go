package acpclient_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/cursor"
	"github.com/JieWaZi/acp-go/pkg/qoder"
	"github.com/JieWaZi/acp-go/pkg/standardacp"
	"github.com/JieWaZi/acp-go/pkg/workbuddy"
)

func TestSubagentProviders(t *testing.T) {
	for _, provider := range []string{"cursor", "opencode", "grok", "kimi", "qoder", "qoder-cn", "workbuddy", "gemini"} {
		t.Run(provider, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cwd := t.TempDir()
			args := []string{"-test.run=^TestSubagentProcess$", "--"}
			env := append(os.Environ(), "CHILD_FIXTURE="+provider, "KIMI_CODE_HOME="+cwd)
			var children []acpmeta.Subagent
			var text []string
			var tools []acp.ToolCallId
			var approvals []acp.ToolCallId
			host := agentclient.HostCallbacks{RequestPermission: func(_ context.Context, scope agentclient.Scope, request acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
				approvals = append(approvals, request.ToolCall.ToolCallId)
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected("ok")}, nil
			}, Observe: func(_ context.Context, scope agentclient.Scope, n acp.SessionNotification) error {
				if a, ok := acpmeta.ReadSubagent(n.Meta); ok {
					if scope.HostInvocationID != "turn" || n.SessionId != "root" {
						return fmt.Errorf("wrong child scope: %+v", scope)
					}
					children = append(children, a)
				}
				if msg := n.Update.AgentMessageChunk; msg != nil {
					text = append(text, msg.Content.Text.Text)
				}
				if tool := n.Update.ToolCall; tool != nil {
					tools = append(tools, tool.ToolCallId)
				}
				return nil
			}}
			var client agentclient.Client
			switch provider {
			case "cursor":
				client, err = cursor.NewClient(ctx, cursor.Options{Executable: exe, PrefixArgs: args, Environment: env, WorkingDirectory: cwd}, host)
			case "workbuddy":
				client, err = workbuddy.NewClient(ctx, workbuddy.Options{Executable: exe, PrefixArgs: args, Environment: env, WorkingDirectory: cwd}, host)
			case "qoder", "qoder-cn":
				client, err = qoder.NewClient(ctx, qoder.Options{RuntimeID: provider, Executable: exe, PrefixArgs: args, Environment: env, WorkingDirectory: cwd}, host)
			default:
				client, err = standardacp.NewClient(ctx, standardacp.Options{Provider: standardacp.Provider(provider), Executable: exe, PrefixArgs: args, Environment: env, WorkingDirectory: cwd}, host)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close(ctx)
			if _, err = client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err = client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd}); err != nil {
				t.Fatal(err)
			}
			run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: "root", Prompt: []acp.ContentBlock{acp.TextBlock("hello")}}, agentclient.PromptOptions{HostInvocationID: "turn"})
			if err != nil {
				t.Fatal(err)
			}
			result := run()
			if result.Outcome == nil || result.Outcome.DeliveryError != nil || !slices.Equal(text, []string{"answer"}) {
				t.Fatalf("parent outcome %+v, texts %q", result, text)
			}
			if provider == "workbuddy" && (len(approvals) != 1 || approvals[0] == "read") {
				t.Fatalf("unscoped child permissions: %q", approvals)
			}
			if provider == "gemini" {
				if len(children) != 0 || !slices.Equal(tools, []acp.ToolCallId{"dispatch"}) {
					t.Fatalf("misidentified ordinary tool %+v %q", children, tools)
				}
				return
			}
			if len(children) == 0 {
				t.Fatal("no native child events")
			}
			evidence, err := json.Marshal(children)
			if err != nil || strings.Contains(string(evidence), "private") {
				t.Fatal("unsafe child evidence")
			}
			last := children[len(children)-1]
			switch provider {
			case "cursor":
				if len(children) != 4 || children[1].Operation == nil || children[1].Operation.Kind != "read" ||
					children[0].ToolCallID != "dispatch" || children[1].Activity != "read" || children[2].ParentID != "child" || children[2].ToolCallID == "dispatch" ||
					last.Status != "completed" || last.Model != "small" || last.Name != "Reader" {
					t.Fatalf("Cursor updates: %+v", children)
				}
			case "opencode":
				if len(children) != 3 || children[1].Operation == nil || children[1].Operation.Kind != "read" || children[1].Activity != "read" || last.ID != "child" || last.Status != "failed" {
					t.Fatalf("OpenCode updates: %+v", children)
				}
			case "kimi":
				if len(children) != 4 || children[0].Task != "Review" || !children[0].DelegationOnly || children[0].ID != "7:dispatch" ||
					children[2].ToolCallID != "7:dispatch" || children[2].ID != "first" || children[2].Status != "completed" || children[2].Result != "done" ||
					last.Task != "Review" || last.ID != "second" || last.Status != "failed" {
					t.Fatalf("Kimi journal: %+v", children)
				}
			case "grok":
				if len(children) != 4 || children[1].Operation == nil || children[1].Operation.File != "main.go" || last.ID != "sa" || last.Status != "completed" || last.Result != "done" || last.Role != "research" {
					t.Fatalf("Grok updates: %+v", children)
				}
			default:
				if !slices.Equal(tools, []acp.ToolCallId{"dispatch"}) || last.Task != "Review" || !last.DelegationOnly || last.Status != "delegated" || last.ToolCallID != "dispatch" || last.Name == "private" ||
					provider == "workbuddy" && (len(children) < 2 || last.Activity != "read" || children[1].Operation == nil || children[1].Operation.Kind != "read") {
					t.Fatalf("delegation: %+v, tools: %q", children, tools)
				}
			}
		})
	}
}

func TestSubagentProcess(t *testing.T) {
	provider := os.Getenv("CHILD_FIXTURE")
	if provider == "" {
		return
	}
	if slices.Contains(os.Args, "--version") {
		fmt.Println("2026.12.01-2cce722")
		os.Exit(0)
	}
	type obj = map[string]any
	in, out := bufio.NewScanner(os.Stdin), json.NewEncoder(os.Stdout)
	emit := func(method string, params obj) {
		_ = out.Encode(obj{"jsonrpc": "2.0", "method": method, "params": params})
	}
	update := func(id string, u obj) { emit("session/update", obj{"sessionId": id, "update": u}) }
	text := func(v string) obj {
		return obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": v}}
	}
	for in.Scan() {
		var req obj
		if json.Unmarshal(in.Bytes(), &req) != nil {
			os.Exit(2)
		}
		result := obj{}
		switch req["method"] {
		case "initialize":
			caps, _ := req["params"].(obj)["clientCapabilities"].(obj)
			meta, _ := caps["_meta"].(obj)
			if caps["subagents"] == nil || provider == "cursor" && meta["subagents"] == nil || provider == "opencode" && meta["opencode/child-session-updates"] != true {
				os.Exit(4)
			}
			result = obj{"protocolVersion": 1, "agentCapabilities": obj{}, "agentInfo": obj{"name": map[string]string{"opencode": "OpenCode", "kimi": "Kimi Code CLI", "gemini": "gemini-cli"}[provider], "version": "2.5.2"}}
			if provider == "grok" {
				result["_meta"] = obj{"grokShell": true}
			}
		case "session/new":
			result = obj{"sessionId": "root"}
			if provider == "kimi" {
				home := os.Getenv("KIMI_CODE_HOME")
				dir := filepath.Join(home, "sessions", "root")
				index, _ := json.Marshal(obj{"sessionId": "root", "sessionDir": dir, "workDir": home})
				if os.MkdirAll(filepath.Join(dir, "agents", "main"), 0700) != nil || os.WriteFile(filepath.Join(home, "session_index.jsonl"), append(index, '\n'), 0600) != nil {
					os.Exit(8)
				}
			}
		case "session/prompt":
			read := obj{"sessionUpdate": "tool_call", "toolCallId": "read", "title": "private", "kind": "read"}
			switch provider {
			case "cursor":
				meta := obj{"cursor": obj{"agentId": "child", "model": "small", "toolCallId": "dispatch"}}
				update("root", obj{"sessionUpdate": "subagent_spawned", "subagentSessionId": "child", "name": "Reader", "task": "private", "_meta": meta})
				update("child", read)
				update("child", text("private"))
				update("child", obj{"sessionUpdate": "subagent_spawned", "subagentSessionId": "nested", "name": "Reader", "_meta": obj{"cursor": obj{"agentId": "nested", "toolCallId": "dispatch"}}})
				update("root", obj{"sessionUpdate": "subagent_state_update", "subagentSessionId": "child", "state": "completed", "_meta": meta})
			case "opencode":
				packet := obj{"type": "status", "status": "running", "rootSessionId": "root", "parentSessionId": "root", "childSessionId": "child", "depth": 1}
				emit("_opencode/session/child_update", packet)
				packet["type"], packet["update"] = "update", read
				emit("_opencode/session/child_update", packet)
				read["_meta"] = obj{"opencode/child-session": obj{"id": "child", "parentID": "root", "depth": 1}}
				update("root", read)
				private := text("private")
				private["_meta"] = read["_meta"]
				update("root", private)
				packet["type"], packet["status"] = "status", "failed"
				delete(packet, "update")
				emit("_opencode/session/child_update", packet)
				emit("_opencode/session/child_update", packet)
			case "grok":
				update("root", obj{"sessionUpdate": "subagent_spawned", "parent_session_id": "root", "subagent_type": "research", "subagent_id": "sa", "child_session_id": "native-child"})
				read["locations"] = []obj{{"path": "/private/main.go"}}
				update("native-child", read)
				emit("_x.ai/session_notification", obj{"sessionId": "root", "update": obj{"sessionUpdate": "subagent_progress", "subagent_id": "sa", "tokens_used": 3}})
				done := obj{"sessionUpdate": "subagent_finished", "subagent_id": "sa", "status": "completed", "output": "done"}
				emit("x.ai/session/update", obj{"sessionId": "root", "update": done})
				update("root", done)
			default:
				meta := obj{}
				dispatch, title := "dispatch", "Agent"
				input := obj{"prompt": "private", "subagent_type": "research", "description": "Review"}
				if provider == "kimi" {
					dispatch, title = "7:dispatch", "AgentSwarm"
					input = obj{"description": "Review", "prompt_template": "Check {{item}}", "items": []string{"one", "two"}}
				}
				switch provider {
				case "workbuddy":
					meta["codebuddy.ai/isSubagent"] = true
				case "qoder", "qoder-cn":
					meta["qoder"] = obj{"toolName": "Agent"}
				}
				update("root", obj{"sessionUpdate": "tool_call", "toolCallId": dispatch, "title": title, "kind": "other", "status": "in_progress", "_meta": meta, "rawInput": input})
				if provider == "workbuddy" {
					child := text("private")
					child["_meta"] = obj{"codebuddy.ai/parentToolCallId": "dispatch"}
					read["_meta"] = child["_meta"]
					update("root", child)
					update("root", read)
					for i, parent := range []string{"unknown", "dispatch"} {
						_ = out.Encode(obj{"jsonrpc": "2.0", "id": 901 + i, "method": "session/request_permission", "params": obj{"sessionId": "root", "toolCall": obj{"toolCallId": "read", "_meta": obj{"codebuddy.ai/parentToolCallId": parent}}, "options": []any{obj{"optionId": "ok", "kind": "allow_once", "name": "Allow"}}}})
						if !in.Scan() {
							os.Exit(10)
						}
					}
				}
				update("root", obj{"sessionUpdate": "tool_call_update", "toolCallId": dispatch, "status": "completed", "title": "new title"})
			}
			if provider == "kimi" {
				const journal = `{"type":"turn.prompt","agentId":"main","turnId":7}
{"type":"subagent.spawned","parentToolCallId":"dispatch","subagentId":"first","subagentName":"Read","parentAgentId":"main"}
{"type":"subagent.spawned","parentToolCallId":"dispatch","subagentId":"second","subagentName":"Read","parentAgentId":"main"}
{"type":"subagent.spawned","parentToolCallId":"old","subagentId":"unrelated","subagentName":"Stale"}
{"type":"subagent.completed","subagentId":"first","resultSummary":"done"}
{"type":"subagent.started","subagentId":"first"}
{"type":"subagent.failed","subagentId":"second","error":"private"}
{"type":"turn.ended","agentId":"main","turnId":7,"reason":"completed"}
{"type":"subagent.completed","subagentId":"second","resultSummary":"stale"}
`
				if os.WriteFile(filepath.Join(os.Getenv("KIMI_CODE_HOME"), "sessions", "root", "agents", "main", "wire.jsonl"), []byte(journal), 0600) != nil {
					os.Exit(9)
				}
			}
			update("root", text("answer"))
			result = obj{"stopReason": "end_turn"}
		default:
			os.Exit(3)
		}
		_ = out.Encode(obj{"jsonrpc": "2.0", "id": req["id"], "result": result})
	}
	os.Exit(0)
}
