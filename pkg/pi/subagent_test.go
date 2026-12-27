package pi

import (
	"context"
	"encoding/json"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

func piSubagents(t *testing.T, lines ...string) []acpmeta.Subagent {
	t.Helper()
	var children []acpmeta.Subagent
	s := &session{id: "pi", client: &Client{}}
	s.client.host.Observe = func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
		if _, err := json.Marshal(n); err != nil {
			t.Error(err)
		}
		if child, ok := acpmeta.ReadSubagent(n.Meta); ok {
			children = append(children, child)
		}
		return nil
	}
	o := &agentclient.NativeOutcome{}
	e := newTurnEvents(s, &invocation{ctx: context.Background()}, o, "input")
	e.apply([]byte(`{"type":"agent_start"}`))
	for _, line := range lines {
		if e.apply([]byte(line)) {
			t.Fatalf("unexpected terminal for %s", line)
		}
	}
	e.finish()
	if o.DeliveryError != nil || o.Turn.Usage != nil || o.FinalMessage != nil || e.lastMessage != nil {
		t.Fatalf("child affected root: %+v", o)
	}
	return children
}

func TestPiSubagentParallelSnapshotAndTerminal(t *testing.T) {
	children := piSubagents(t,
		`{"type":"tool_execution_start","toolCallId":"call","toolName":"subagent"}`,
		`{"type":"tool_execution_update","toolCallId":"call","partialResult":{"details":{"mode":"parallel","results":[{"agent":"read","exitCode":0,"task":"private input","messages":[{"role":"assistant","content":[{"type":"toolCall","name":"ls","arguments":{"path":"secret"}}]}]},{"agent":"read","exitCode":-1}]}}}`,
		`{"type":"tool_execution_end","toolCallId":"call","isError":true,"result":{"details":{"mode":"parallel","results":[{"agent":"read","model":"model-a","exitCode":0,"stopReason":"stop","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"private"},{"type":"text","text":"found it"}],"usage":{"input":35}}]},{"agent":"read","exitCode":0,"stopReason":"error","stderr":"private"}]}}}`)
	if len(children) != 4 || children[0].Status != "running" || children[0].Activity != "ls" || children[0].Result != "" || children[1].Status != "running" ||
		children[2].Status != "completed" || children[2].Result != "found it" || children[2].Model != "model-a" || children[3].Status != "failed" || children[3].Result != "" ||
		children[0].ID == children[1].ID || children[0].ID != children[2].ID || children[1].ID != children[3].ID || children[3].ToolCallID != "call" {
		t.Fatalf("parallel observations: %+v", children)
	}
}

func TestPiSubagentChainStopsAndUnknownExtensionIsIgnored(t *testing.T) {
	children := piSubagents(t,
		`{"type":"tool_execution_start","toolCallId":"other","toolName":"read"}`,
		`{"type":"tool_execution_end","toolCallId":"other","toolName":"subagent","result":{"details":{"mode":"single","results":[{"agent":"fake","exitCode":0}]}}}`,
		`{"type":"tool_execution_start","toolCallId":"empty","toolName":"subagent"}`,
		`{"type":"tool_execution_end","toolCallId":"empty","result":{"details":{"mode":"invalid","results":[{"agent":"fake","exitCode":0}]}}}`,
		`{"type":"tool_execution_start","toolCallId":"chain","toolName":"subagent"}`,
		`{"type":"tool_execution_end","toolCallId":"chain","isError":true,"result":{"details":{"mode":"chain","results":[{"agent":"first","step":1,"exitCode":0},{"agent":"second","step":2,"exitCode":1,"stopReason":"aborted"}]}}}`)
	if len(children) != 2 || children[0].Name != "first" || children[0].Status != "completed" || children[1].Name != "second" || children[1].Status != "cancelled" {
		t.Fatalf("chain and extension filtering: %+v", children)
	}
}

func TestPiSubagentOperationSnapshotsAreIdempotent(t *testing.T) {
	const progress = `{"type":"tool_execution_update","toolCallId":"call","partialResult":{"details":{"mode":"single","results":[{"agent":"audit","exitCode":0,"task":"private","messages":[{"role":"assistant","content":[{"type":"toolCall","id":"read","name":"write","arguments":{"path":"/private/main.go"}}]}]}]}}}`
	children := piSubagents(t,
		`{"type":"tool_execution_start","toolCallId":"call","toolName":"subagent"}`, progress, progress,
		`{"type":"tool_execution_end","toolCallId":"call","result":{"details":{"mode":"single","results":[{"agent":"audit","exitCode":0,"stopReason":"stop","messages":[{"role":"assistant","content":[{"type":"toolCall","id":"read","name":"write","arguments":{"path":"/private/main.go"}}]},{"role":"toolResult","toolCallId":"read","content":"private","isError":false},{"role":"assistant","content":[{"type":"text","text":"first"},{"type":"thinking","text":"private"},{"type":"text","text":"last"}]}]}]}}}`)
	var ops []acpmeta.SubagentOperation
	for _, child := range children {
		if child.Operation != nil {
			ops = append(ops, *child.Operation)
		}
		if child.Task != "" {
			t.Fatal("raw task disclosed")
		}
	}
	if len(ops) != 2 || children[0].Activity != "edit" || ops[0].Status != "running" || ops[1].Status != "completed" || ops[0].File != "main.go" || ops[0].ID != "read" || children[len(children)-1].Result != "first\nlast" {
		t.Fatalf("%+v %+v", ops, children)
	}
}
