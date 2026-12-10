package afagent_test

import (
	"context"
	"testing"

	"github.com/omniaura/agentflow/runtime/afagent"
	"github.com/omniaura/agentflow/runtime/afcomputer"
	"github.com/omniaura/agentflow/runtime/afvfs"
)

// TestResumeLeavesEnclosingRecorder: resuming a task inside another
// task's run resumes it on its own computer without recording that
// computer as the enclosing task's.
func TestResumeLeavesEnclosingRecorder(t *testing.T) {
	own := afcomputer.Virtual(afvfs.Limits{})
	ctx, enclosing := afcomputer.RecordComputer(context.Background())
	var ranOn afcomputer.Computer
	sub := afagent.Subtask{Agent: "child", Run: func(ctx context.Context, system string, tools []afagent.ToolSpec, messages []afagent.Message) (afagent.Result, string, error) {
		ranOn = afcomputer.FromContext(ctx)
		return afagent.Result{}, "done", nil
	}}
	ti := &afagent.TaskInterrupt{Agent: "child", Call: afagent.ToolCall{ID: "c1", Name: "child"}, Computer: own}
	answer, err := afagent.ResumeSubtask(ctx, sub, ti, nil)
	if err != nil || answer.Content != "done" {
		t.Fatalf("ResumeSubtask = %+v, %v", answer, err)
	}
	if ranOn != own {
		t.Fatalf("the task resumed on %v, not its own computer", ranOn)
	}
	if c := enclosing(); c != nil {
		t.Fatalf("the enclosing task's recorder took the resumed task's computer: %v", c)
	}
}
