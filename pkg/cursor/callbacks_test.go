package cursor

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestNativeTaskAndImageProgress(t *testing.T) {
	codec := privateProtocol{}
	task, err, handled := codec.DecodeProgress(updateTask, json.RawMessage(`{"toolCallId":"sub","agentId":"a","subagentType":"explore","model":"model-a","durationMs":0,"description":"Review","prompt":"internal"}`))
	if !handled || err != nil || task.Update == nil || task.Update.ToolCallUpdate == nil {
		t.Fatalf("task = %+v, %v", task, err)
	}
	call := task.Update.ToolCallUpdate
	want := map[string]any{"agentId": "a", "subagentType": "explore", "model": "model-a", "durationMs": int64(0)}
	if call.ToolCallId != "sub" || !reflect.DeepEqual(call.Meta[updateTask], want) || len(call.Content) != 1 {
		t.Fatalf("task update = %+v", call)
	}
	image, err, handled := codec.DecodeProgress(generateImage, json.RawMessage(`{"toolCallId":"image","filePath":"out.png","referenceImagePaths":["in.png"]}`))
	if !handled || err != nil || image.Update == nil || image.Update.ToolCallUpdate == nil {
		t.Fatalf("image = %+v, %v", image, err)
	}
	call = image.Update.ToolCallUpdate
	if len(call.Content) != 0 || len(call.Locations) != 1 || call.Locations[0].Path != "out.png" || !reflect.DeepEqual(call.Meta[generateImage], map[string]any{"referenceImagePaths": []string{"in.png"}}) {
		t.Fatalf("image update = %+v", call)
	}
}
