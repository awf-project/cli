package main

import (
	"context"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const (
	operationBuild          = "docker.build"
	operationPush           = "docker.push"
	operationRun            = "docker.run"
	operationStop           = "docker.stop"
	operationComposeUp      = "docker.compose_up"
	operationComposeDown    = "docker.compose_down"
	operationInspect        = "docker.inspect"
	dockerRunStepType       = "run"
	legacyDockerRunStepType = "docker_run"
)

type EngineClient interface {
	Build(context.Context, BuildRequest) (BuildResult, error)
	Push(context.Context, PushRequest) (PushResult, error)
	Create(context.Context, RunRequest) (string, error)
	Start(context.Context, string) error
	Capture(context.Context, string) (CapturedOutput, error)
	Wait(context.Context, string) (int, error)
	Stop(context.Context, StopRequest) error
	Remove(context.Context, string) error
	Inspect(context.Context, InspectRequest) (InspectResult, error)
	Close() error
}

type streamingEngineClient interface {
	BuildWithOutput(context.Context, BuildRequest, sdk.ExecutionOutputWriter) (BuildResult, error)
	CaptureWithOutput(context.Context, string, sdk.ExecutionOutputWriter) (CapturedOutput, error)
}

func dockerOperationSchemas() map[string]sdk.OperationMeta {
	input := func(name, kind string, required bool, description string) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: kind, Required: required, Description: description}
	}
	output := func(name, kind, description string) sdk.OutputMeta {
		return sdk.OutputMeta{Name: name, Type: kind, Description: description}
	}
	return map[string]sdk.OperationMeta{
		operationBuild: {Description: "Build a Docker image", Inputs: []sdk.InputMeta{
			input("context", sdk.InputTypeString, true, "Build context"), input("tag", sdk.InputTypeString, true, "Image tag"),
			input("dockerfile", sdk.InputTypeString, false, "Dockerfile path"), input("target", sdk.InputTypeString, false, "Build target"),
			input("build_args", sdk.InputTypeObject, false, "Build arguments"), input("working_dir", sdk.InputTypeString, false, "Workflow working directory"),
		}, Outputs: []sdk.OutputMeta{output("image_id", sdk.InputTypeString, "Image ID"), output("tag", sdk.InputTypeString, "Image tag"), output("size", sdk.InputTypeInteger, "Image size in bytes")}},
		operationPush: {Description: "Push a Docker image", Inputs: []sdk.InputMeta{input("tag", sdk.InputTypeString, true, "Local image tag"), input("registry", sdk.InputTypeString, false, "Target registry")}, Outputs: []sdk.OutputMeta{output("digest", sdk.InputTypeString, "Image digest"), output("tag", sdk.InputTypeString, "Canonical target tag")}},
		operationRun: {Description: "Run a Docker container", Inputs: []sdk.InputMeta{
			input("image", sdk.InputTypeString, true, "Image reference"), input("command", sdk.InputTypeString, false, "Whitespace-delimited command"), input("argv", sdk.InputTypeArray, false, "Exact command arguments"),
			input("env", sdk.InputTypeObject, false, "Environment"), input("volumes", sdk.InputTypeArray, false, "Bind mounts"),
			input("ports", sdk.InputTypeArray, false, "Port mappings"), input("timeout", sdk.InputTypeInteger, false, "Timeout in seconds"),
			input("working_dir", sdk.InputTypeString, false, "Workflow working directory"),
		}, Outputs: []sdk.OutputMeta{output("exit_code", sdk.InputTypeInteger, "Container exit code"), output("stdout", sdk.InputTypeString, "Standard output"), output("stderr", sdk.InputTypeString, "Standard error")}},
		operationStop:        {Description: "Stop a Docker container", Inputs: []sdk.InputMeta{input("container_id", sdk.InputTypeString, true, "Container ID"), input("timeout", sdk.InputTypeInteger, false, "Grace period in seconds")}, Outputs: []sdk.OutputMeta{output("ok", sdk.InputTypeBoolean, "Stop status")}},
		operationComposeUp:   {Description: "Start Docker Compose services", Inputs: []sdk.InputMeta{input("file", sdk.InputTypeString, false, "Compose file"), input("services", sdk.InputTypeArray, false, "Services"), input("detach", sdk.InputTypeBoolean, false, "Detached mode"), input("working_dir", sdk.InputTypeString, false, "Workflow working directory")}, Outputs: []sdk.OutputMeta{output("services", sdk.InputTypeArray, "Service states")}},
		operationComposeDown: {Description: "Stop Docker Compose services", Inputs: []sdk.InputMeta{input("file", sdk.InputTypeString, false, "Compose file"), input("volumes", sdk.InputTypeBoolean, false, "Remove volumes"), input("working_dir", sdk.InputTypeString, false, "Workflow working directory")}, Outputs: []sdk.OutputMeta{output("ok", sdk.InputTypeBoolean, "Stop status")}},
		operationInspect:     {Description: "Inspect a Docker object", Inputs: []sdk.InputMeta{input("target", sdk.InputTypeString, true, "Object reference")}, Outputs: []sdk.OutputMeta{output("info", sdk.InputTypeObject, "Inspection data")}},
	}
}
