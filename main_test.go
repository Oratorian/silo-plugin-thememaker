package main

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestScheduledPreviewAcknowledgesActivePreview(t *testing.T) {
	active := &themeRun{mode: "preview", finished: make(chan struct{})}
	task := &themeTask{lifetime: t.Context(), activeRun: active}
	response, err := task.Run(t.Context(), &pluginv1.RunScheduledTaskRequest{TaskKey: "plugin:11:preview"})
	if err != nil {
		t.Fatal(err)
	}
	fields := response.GetOutput().GetFields()
	if fields["status"].GetStringValue() != "running" || !fields["already_running"].GetBoolValue() || task.activeRun != active {
		t.Fatalf("the duplicate should report the active Preview, got %v", response)
	}
	_, err = task.Run(t.Context(), &pluginv1.RunScheduledTaskRequest{TaskKey: "plugin:11:generate"})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("Generate should not overlap Preview, got %v", err)
	}
}
