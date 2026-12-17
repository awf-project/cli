package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type DockerPlugin struct {
	sdk.BasePlugin

	openEngine  func(context.Context, DockerConfig) (EngineClient, error)
	openCompose func(DockerConfig) (ComposeRunner, error)
	initMu      sync.Mutex
	stateMu     sync.RWMutex
	activeRuns  sync.WaitGroup
	runContext  context.Context
	cancelRuns  context.CancelFunc
	engine      EngineClient
	compose     ComposeRunner
	config      DockerConfig
	pluginRoot  string
}

func newDockerPlugin(
	openEngine func(context.Context, DockerConfig) (EngineClient, error),
	openCompose func(DockerConfig) (ComposeRunner, error),
) *DockerPlugin {
	return &DockerPlugin{
		BasePlugin: sdk.BasePlugin{
			PluginName:    "docker",
			PluginVersion: "1.0.0",
		},
		openEngine:  openEngine,
		openCompose: openCompose,
	}
}

func (p *DockerPlugin) Init(ctx context.Context, values map[string]any) error {
	config, err := normalizeDockerConfig(values)
	if err != nil {
		return err
	}
	pluginRoot, err := os.Getwd()
	if err != nil {
		return operationFailedError("initialize plugin", nil)
	}
	p.initMu.Lock()
	defer p.initMu.Unlock()
	p.stateMu.RLock()
	alreadyInitialized := p.engine != nil && p.compose != nil
	p.stateMu.RUnlock()
	if alreadyInitialized {
		return nil
	}
	if p.openEngine == nil || p.openCompose == nil {
		return operationFailedError("initialize plugin", nil)
	}

	engine, err := p.openEngine(ctx, config)
	if err != nil {
		return operationFailedError("initialize engine", initializationContextCause(ctx, err))
	}
	compose, err := p.openCompose(config)
	if err != nil {
		closeErr := engine.Close()
		return errors.Join(operationFailedError("initialize compose", nil), redactCloseError("engine", closeErr))
	}

	p.stateMu.Lock()
	p.runContext, p.cancelRuns = context.WithCancel(context.Background())
	p.engine = engine
	p.compose = compose
	p.config = config
	p.pluginRoot = pluginRoot
	p.stateMu.Unlock()
	return nil
}

func (p *DockerPlugin) Shutdown(_ context.Context) error {
	p.initMu.Lock()
	defer p.initMu.Unlock()
	p.stateMu.Lock()
	engine, compose := p.engine, p.compose
	if p.cancelRuns != nil {
		p.cancelRuns()
	}
	p.engine = nil
	p.compose = nil
	p.config = DockerConfig{}
	p.pluginRoot = ""
	p.stateMu.Unlock()

	p.activeRuns.Wait()

	var closeErr error
	if compose != nil {
		closeErr = errors.Join(closeErr, redactCloseError("compose", compose.Close()))
	}
	if engine != nil {
		closeErr = errors.Join(closeErr, redactCloseError("engine", engine.Close()))
	}
	return closeErr
}

func (p *DockerPlugin) Operations() []string {
	return []string{"build", "push", "run", "stop", "compose_up", "compose_down", "inspect"}
}

func (p *DockerPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	metadata, ok := dockerOperationSchemas()["docker."+name]
	return metadata, ok
}

func (p *DockerPlugin) HandleOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	if _, known := p.GetOperationSchema(name); !known {
		return nil, invalidInputError("operation", "unknown operation")
	}
	engine, compose, config, pluginRoot, ok := p.dependencies()
	if !ok {
		return nil, operationFailedError("plugin is not initialized", nil)
	}
	service := newEngineService(engine)
	switch name {
	case "build":
		return handleBuild(ctx, inputs, service, config, pluginRoot)
	case "push":
		return handlePush(ctx, inputs, service, config)
	case "run":
		return p.handleRunWithOutput(ctx, inputs, nil)
	case "stop":
		return handleStop(ctx, inputs, service)
	case "compose_up":
		return handleComposeUp(ctx, inputs, compose, config, pluginRoot)
	case "compose_down":
		return handleComposeDown(ctx, inputs, compose, config, pluginRoot)
	case "inspect":
		return handleInspect(ctx, inputs, service)
	}
	return nil, invalidInputError("operation", "unknown operation")
}

func (p *DockerPlugin) HandleOperationStream(ctx context.Context, name string, inputs map[string]any, write sdk.ExecutionOutputWriter) (*sdk.OperationResult, error) {
	if name != "build" && name != "run" {
		return p.HandleOperation(ctx, name, inputs)
	}
	engine, _, config, pluginRoot, ok := p.dependencies()
	if !ok {
		return nil, operationFailedError("plugin is not initialized", nil)
	}
	if name == "build" {
		return handleBuildWithOutput(ctx, inputs, newEngineService(engine), config, pluginRoot, write)
	}
	return p.handleRunWithOutput(ctx, inputs, write)
}

func handleBuild(ctx context.Context, inputs map[string]any, service *EngineService, config DockerConfig, root string) (*sdk.OperationResult, error) {
	return handleBuildWithOutput(ctx, inputs, service, config, root, nil)
}

func handleBuildWithOutput(ctx context.Context, inputs map[string]any, service *EngineService, config DockerConfig, root string, write sdk.ExecutionOutputWriter) (*sdk.OperationResult, error) {
	request, err := normalizeBuildRequest(inputs, config, root)
	if err != nil {
		return nil, err
	}
	result, err := service.BuildWithOutput(ctx, request, write)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"image_id": result.ImageID, "tag": result.Tag, "size": result.Size}), nil
}

func handlePush(ctx context.Context, inputs map[string]any, service *EngineService, config DockerConfig) (*sdk.OperationResult, error) {
	request, err := normalizePushRequest(inputs, config)
	if err != nil {
		return nil, err
	}
	result, err := service.Push(ctx, request)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"digest": result.Digest, "tag": result.Tag}), nil
}

func handleStop(ctx context.Context, inputs map[string]any, service *EngineService) (*sdk.OperationResult, error) {
	request, err := normalizeStopRequest(inputs)
	if err != nil {
		return nil, err
	}
	result, err := service.Stop(ctx, request)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"ok": result.OK}), nil
}

func handleComposeUp(ctx context.Context, inputs map[string]any, runner ComposeRunner, config DockerConfig, root string) (*sdk.OperationResult, error) {
	request, err := normalizeComposeRequest(inputs, config, root)
	if err != nil {
		return nil, err
	}
	result, err := newComposeAdapter(runner).ComposeUp(ctx, request)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"services": result.Services}), nil
}

func handleComposeDown(ctx context.Context, inputs map[string]any, runner ComposeRunner, config DockerConfig, root string) (*sdk.OperationResult, error) {
	request, err := normalizeComposeRequest(inputs, config, root)
	if err != nil {
		return nil, err
	}
	result, err := newComposeAdapter(runner).ComposeDown(ctx, request)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"ok": result.OK}), nil
}

func handleInspect(ctx context.Context, inputs map[string]any, service *EngineService) (*sdk.OperationResult, error) {
	request, err := normalizeInspectRequest(inputs)
	if err != nil {
		return nil, err
	}
	result, err := service.Inspect(ctx, request)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", map[string]any{"info": result.Info}), nil
}

func (p *DockerPlugin) StepTypes() []sdk.StepTypeInfo {
	return []sdk.StepTypeInfo{
		{Name: dockerRunStepType, Description: "Run a Docker container"},
		{Name: legacyDockerRunStepType, Description: "Run a Docker container (legacy alias)"},
	}
}

func (p *DockerPlugin) ExecuteStep(ctx context.Context, request sdk.StepExecuteRequest) (sdk.StepExecuteResult, error) {
	return p.ExecuteStepStream(ctx, request, nil)
}

func (p *DockerPlugin) ExecuteStepStream(ctx context.Context, request sdk.StepExecuteRequest, write sdk.ExecutionOutputWriter) (sdk.StepExecuteResult, error) {
	if request.StepType != dockerRunStepType && request.StepType != legacyDockerRunStepType {
		return sdk.StepExecuteResult{}, invalidInputError("step_type", "unknown step type")
	}
	inputs := make(map[string]any, len(request.Config)+len(request.Inputs))
	for key, value := range request.Inputs {
		inputs[key] = value
	}
	// The two command forms represent the same setting. An explicit form
	// suppresses either form inherited from the workflow inputs.
	_, hasCommand := request.Config["command"]
	_, hasArgv := request.Config["argv"]
	if hasCommand || hasArgv {
		delete(inputs, "command")
		delete(inputs, "argv")
	}
	for key, value := range request.Config {
		inputs[key] = value
	}
	result, err := p.HandleOperationStream(ctx, "run", inputs, write)
	if err != nil {
		return sdk.StepExecuteResult{}, err
	}
	exitCode, ok := result.Data["exit_code"].(int)
	if !ok {
		return sdk.StepExecuteResult{}, operationFailedError("decode run result", nil)
	}
	return sdk.StepExecuteResult{
		Output:   result.Output,
		Data:     result.Data,
		ExitCode: int32(exitCode), //nolint:gosec // Docker process exit codes are bounded to the unsigned byte range.
	}, nil
}

func (p *DockerPlugin) dependencies() (EngineClient, ComposeRunner, DockerConfig, string, bool) {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.engine, p.compose, p.config, p.pluginRoot, p.engine != nil && p.compose != nil
}

func (p *DockerPlugin) handleRunWithOutput(ctx context.Context, inputs map[string]any, write sdk.ExecutionOutputWriter) (*sdk.OperationResult, error) {
	p.stateMu.RLock()
	if p.engine == nil {
		p.stateMu.RUnlock()
		return nil, operationFailedError("plugin is not initialized", nil)
	}
	engine, config, pluginRoot := p.engine, p.config, p.pluginRoot
	lifetime := p.runContext
	p.activeRuns.Add(1)
	p.stateMu.RUnlock()
	defer p.activeRuns.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(lifetime, cancel)
	defer stop()
	defer cancel()

	request, err := normalizeRunRequest(inputs, config, pluginRoot)
	if err != nil {
		return nil, err
	}
	request.Timeout = mergeRunTimeout(request.Timeout, config.DefaultTimeout)
	result, err := newEngineService(engine).RunWithOutput(ctx, request, write)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"exit_code": result.ExitCode, "stdout": result.Stdout, "stderr": result.Stderr}
	if result.ExitCode != 0 {
		return &sdk.OperationResult{Success: false, Output: result.Stdout, Data: data, Error: "docker run exited non-zero"}, nil
	}
	return sdk.NewSuccessResult(result.Stdout, data), nil
}

func initializationContextCause(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("initialization context: %w", ctx.Err())
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return nil
}

func redactCloseError(resource string, err error) error {
	if err == nil {
		return nil
	}
	return operationFailedError(resource+" close", nil)
}

var (
	_ sdk.Plugin                     = (*DockerPlugin)(nil)
	_ sdk.OperationProvider          = (*DockerPlugin)(nil)
	_ sdk.OperationSchemaProvider    = (*DockerPlugin)(nil)
	_ sdk.StepTypeHandler            = (*DockerPlugin)(nil)
	_ sdk.StreamingOperationProvider = (*DockerPlugin)(nil)
	_ sdk.StreamingStepTypeHandler   = (*DockerPlugin)(nil)
)
