package repository

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
)

// mapToDomain converts a yamlWorkflow to a domain Workflow.
func mapToDomain(filePath string, y *yamlWorkflow) (*workflow.Workflow, error) {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		absPath = filePath
	}

	wf := &workflow.Workflow{
		Name:        y.Name,
		Description: y.Description,
		Version:     y.Version,
		Author:      y.Author,
		Tags:        y.Tags,
		Env:         y.Env,
		Initial:     y.States.Initial,
		Inputs:      mapInputs(y.Inputs),
		Steps:       make(map[string]*workflow.Step),
		Hooks:       mapWorkflowHooks(y.Hooks),
		Plugins:     y.Plugins,
		Requires:    mapRequirements(y.Requires),
		SourceDir:   filepath.Dir(absPath),
	}

	schemaReference, err := mapSchemaReference(y.Schema)
	if err != nil {
		return nil, err
	}
	wf.Schema = schemaReference

	// Map steps and collect synthesized inline error terminals
	for name := range y.States.Steps {
		step := y.States.Steps[name]
		domainStep, err := mapStep(filePath, name, &step)
		if err != nil {
			return nil, err
		}
		wf.Steps[name] = domainStep

		// Inline on_failure: synthesize and inject a terminal step for this step
		if obj, ok := step.OnFailure.(map[string]any); ok {
			synthYAML, err := synthesizeInlineErrorTerminal(name, obj)
			if err != nil {
				return nil, err
			}
			synthName := "__inline_error_" + name
			synthStep, err := mapStep(filePath, synthName, synthYAML)
			if err != nil {
				return nil, err
			}
			wf.Steps[synthName] = synthStep
		}
	}

	// Resolve plugin aliases in step types at parse time.
	// "pg.query" with alias pg→database becomes "database.query".
	if len(wf.Plugins) > 0 {
		for _, step := range wf.Steps {
			step.Type = workflow.StepType(wf.ResolveStepType(string(step.Type)))
		}
	}

	return wf, nil
}

func mapSchemaReference(y *yamlSchemaReference) (*schema.Reference, error) {
	if y == nil {
		var absent *schema.Reference
		return absent, nil
	}
	if strings.TrimSpace(y.ID) == "" && strings.TrimSpace(y.Version) == "" {
		return nil, errors.Join(
			newSchemaReferenceMappingError(y.ID, y.Version, "schema ID is empty"),
			newSchemaReferenceMappingError(schema.WorkflowSchemaID, y.Version, "schema version is empty"),
		)
	}

	reference, err := schema.ParseReference(y.ID, y.Version)
	if err != nil {
		var invalid *schema.InvalidReferenceError
		if !errors.As(err, &invalid) {
			return nil, err
		}

		diagnostic, ok := schema.DiagnosticForError(invalid)
		if !ok {
			return nil, err
		}
		return nil, &schemaReferenceMappingError{
			path:   diagnostic.Path,
			reason: invalid.Reason,
			cause:  invalid,
		}
	}

	return &reference, nil
}

func newSchemaReferenceMappingError(id, version, reason string) *schemaReferenceMappingError {
	invalid := &schema.InvalidReferenceError{ID: id, Version: version, Reason: reason}
	diagnostic, _ := schema.DiagnosticForError(invalid)
	return &schemaReferenceMappingError{path: diagnostic.Path, reason: reason, cause: invalid}
}

type schemaReferenceMappingError struct {
	path   string
	reason string
	cause  *schema.InvalidReferenceError
}

func (e *schemaReferenceMappingError) Error() string {
	return "invalid schema reference at " + e.path + ": " + e.reason
}

func (e *schemaReferenceMappingError) Unwrap() error {
	return e.cause
}

// mapInputs converts yamlInput slice to domain Input slice.
func mapInputs(inputs []yamlInput) []workflow.Input {
	result := make([]workflow.Input, len(inputs))
	for i, inp := range inputs {
		result[i] = workflow.Input{
			Name:        inp.Name,
			Type:        inp.Type,
			Description: inp.Description,
			Required:    inp.Required,
			Default:     inp.Default,
			Validation:  mapInputValidation(inp.Validation),
		}
	}
	return result
}

// mapInputValidation converts yamlInputValidation to domain InputValidation.
func mapInputValidation(v *yamlInputValidation) *workflow.InputValidation {
	if v == nil {
		return nil
	}
	return &workflow.InputValidation{
		Pattern:       v.Pattern,
		Enum:          v.Enum,
		Min:           v.Min,
		Max:           v.Max,
		FileExists:    v.FileExists,
		FileExtension: v.FileExtension,
	}
}

// mapStep converts yamlStep to domain Step.
func mapStep(filePath, name string, y *yamlStep) (*workflow.Step, error) {
	stepType, err := parseStepType(y.Type)
	if err != nil {
		return nil, NewParseError(filePath, "states."+name+".type", err.Error())
	}

	// For operation-type steps, "inputs:" in YAML maps to CallInputs (yaml:"inputs")
	// but should populate OperationInputs. Remap when OperationInputs is empty.
	operationInputs := y.OperationInputs
	if stepType == workflow.StepTypeOperation && len(operationInputs) == 0 && len(y.CallInputs) > 0 {
		operationInputs = make(map[string]any, len(y.CallInputs))
		maps.Copy(operationInputs, y.CallInputs)
	}

	// Handle polymorphic OnFailure: string (step name) or inline error object
	onFailureStr, err := normalizeOnFailure(filePath, name, y.OnFailure)
	if err != nil {
		return nil, err
	}

	step := &workflow.Step{
		Name:            name,
		Type:            stepType,
		Description:     y.Description,
		Command:         y.Command,
		ScriptFile:      y.ScriptFile,
		Dir:             y.Dir,
		Operation:       y.Operation,
		OperationInputs: operationInputs,
		Branches:        y.Parallel,
		Strategy:        y.Strategy,
		MaxConcurrent:   y.MaxConcurrent,
		OnSuccess:       y.OnSuccess,
		OnFailure:       onFailureStr,
		Transitions:     mapTransitions(y.Transitions),
		DependsOn:       y.DependsOn,
		ContinueOnError: y.ContinueOnError,
		Capture:         mapCapture(y.Capture),
		Hooks:           mapStepHooks(y.Hooks),
		Status:          workflow.TerminalStatus(y.Status),
		Message:         y.Message,
		ExitCode:        y.ExitCode,
		Loop:            mapLoopConfig(y),
		TemplateRef:     mapTemplateRef(y.UseTemplate, y.Parameters),
		CallWorkflow:    mapCallWorkflowFlat(y),
		Agent:           mapAgentConfigFlat(y),
		Config:          y.Config,
	}

	// Parse retry
	retry, err := mapRetry(y.Retry)
	if err != nil {
		return nil, NewParseError(filePath, "states."+name+".retry", err.Error())
	}
	step.Retry = retry

	// Parse timeout
	if y.Timeout != "" {
		d, parseErr := parseDuration(y.Timeout)
		if parseErr != nil {
			return nil, NewParseError(filePath, "states."+name+".timeout", "invalid duration: "+y.Timeout)
		}
		if d < 0 {
			return nil, NewParseError(filePath, "states."+name+".timeout", "timeout must be non-negative")
		}
		step.TimeoutSet = true
		if step.Type == workflow.StepTypeAgent && step.Agent != nil {
			step.Agent.Timeout = int(d.Seconds())
		} else if step.Type != workflow.StepTypeAgent {
			step.Timeout = int(d.Seconds())
		}
	}

	// Parse skill references
	skillRefs, err := mapSkillRefs(y.Skills)
	if err != nil {
		return nil, NewParseError(filePath, "states."+name+".skills", err.Error())
	}
	step.Skills = skillRefs

	// Parse MCP proxy configuration
	mcpProxy, err := mapMCPProxy(y.MCPProxy)
	if err != nil {
		return nil, NewParseError(filePath, "states."+name+".mcp_proxy", err.Error())
	}
	step.MCPProxy = mcpProxy

	return step, nil
}

// BuiltinStepTypes maps accepted YAML discriminators to their canonical types.
// Return a copy so discovery cannot mutate the loader's vocabulary.
func BuiltinStepTypes() map[string]workflow.StepType {
	return maps.Clone(builtinStepTypes)
}

var builtinStepTypes = map[string]workflow.StepType{
	"step": workflow.StepTypeCommand, "command": workflow.StepTypeCommand,
	"parallel": workflow.StepTypeParallel, "terminal": workflow.StepTypeTerminal,
	"for_each": workflow.StepTypeForEach, "while": workflow.StepTypeWhile,
	"operation": workflow.StepTypeOperation, "call_workflow": workflow.StepTypeCallWorkflow,
	"agent": workflow.StepTypeAgent,
}

func parseStepType(s string) (workflow.StepType, error) {
	if t, ok := builtinStepTypes[strings.ToLower(s)]; ok {
		return t, nil
	}
	if workflow.IsQualifiedStepType(s) {
		return workflow.StepType(s), nil
	}
	return "", NewParseError("", "", "unknown step type: "+s)
}

// mapRetry converts yamlRetry to domain RetryConfig.
func mapRetry(y *yamlRetry) (*workflow.RetryConfig, error) {
	if y == nil {
		var absentRetry *workflow.RetryConfig
		return absentRetry, nil
	}

	initialDelayMs := 0
	if y.InitialDelay != "" {
		d, err := parseDuration(y.InitialDelay)
		if err != nil {
			return nil, fmt.Errorf("initial_delay: %w", err)
		}
		initialDelayMs = int(d.Milliseconds())
	}

	maxDelayMs := 0
	if y.MaxDelay != "" {
		d, err := parseDuration(y.MaxDelay)
		if err != nil {
			return nil, fmt.Errorf("max_delay: %w", err)
		}
		maxDelayMs = int(d.Milliseconds())
	}

	// Default multiplier to 2.0 when omitted (nil pointer means field was not set).
	multiplier := 2.0
	if y.Multiplier != nil {
		multiplier = *y.Multiplier
	}

	return &workflow.RetryConfig{
		MaxAttempts:        y.MaxAttempts,
		InitialDelayMs:     initialDelayMs,
		MaxDelayMs:         maxDelayMs,
		Backoff:            y.Backoff,
		Multiplier:         multiplier,
		Jitter:             y.Jitter,
		RetryableExitCodes: y.RetryableExitCodes,
	}, nil
}

// mapCapture converts yamlCapture to domain CaptureConfig.
func mapCapture(y *yamlCapture) *workflow.CaptureConfig {
	if y == nil {
		return nil
	}
	return &workflow.CaptureConfig{
		Stdout:   y.Stdout,
		Stderr:   y.Stderr,
		MaxSize:  y.MaxSize,
		Encoding: y.Encoding,
	}
}

// mapLoopConfig converts yamlStep loop fields to domain LoopConfig.
func mapLoopConfig(y *yamlStep) *workflow.LoopConfig {
	// Check if this is a loop step
	hasItems := y.Items != nil
	hasWhile := y.While != ""

	if !hasItems && !hasWhile {
		return nil
	}

	var loopType workflow.LoopType
	var items string

	if hasItems {
		loopType = workflow.LoopTypeForEach
		switch v := y.Items.(type) {
		case string:
			items = v
		case []any:
			// Convert to JSON string for later parsing
			b, _ := json.Marshal(v)
			items = string(b)
		}
	} else {
		loopType = workflow.LoopTypeWhile
	}

	var maxIter int
	var maxIterExpr string
	var maxIterExplicitlySet bool
	switch v := y.MaxIterations.(type) {
	case int:
		maxIter = v
		// Zero is treated as "use default", so don't mark as explicitly set
		if v != 0 {
			maxIterExplicitlySet = true
		}
	case string:
		// Dynamic expression - store for runtime resolution
		// Empty string is treated as unset
		if v != "" {
			maxIterExpr = v
			maxIterExplicitlySet = true
		}
	case nil:
		// Not set - use default
	default:
		// Unexpected type - use default (validation will catch invalid types)
	}
	if maxIter == 0 && maxIterExpr == "" && !maxIterExplicitlySet {
		maxIter = workflow.DefaultMaxIterations
	}

	return &workflow.LoopConfig{
		Type:                       loopType,
		Items:                      items,
		Condition:                  y.While,
		Body:                       y.Body,
		MaxIterations:              maxIter,
		MaxIterationsExpr:          maxIterExpr,
		MaxIterationsExplicitlySet: maxIterExplicitlySet,
		BreakCondition:             y.BreakWhen,
		OnComplete:                 y.OnComplete,
	}
}

// mapWorkflowHooks converts yamlWorkflowHooks to domain WorkflowHooks.
func mapWorkflowHooks(y *yamlWorkflowHooks) workflow.WorkflowHooks {
	if y == nil {
		return workflow.WorkflowHooks{}
	}
	return workflow.WorkflowHooks{
		WorkflowStart:  mapHook(y.WorkflowStart),
		WorkflowEnd:    mapHook(y.WorkflowEnd),
		WorkflowError:  mapHook(y.WorkflowError),
		WorkflowCancel: mapHook(y.WorkflowCancel),
	}
}

// mapStepHooks converts yamlStepHooks to domain StepHooks.
func mapStepHooks(y *yamlStepHooks) workflow.StepHooks {
	if y == nil {
		return workflow.StepHooks{}
	}
	return workflow.StepHooks{
		Pre:  mapHook(y.Pre),
		Post: mapHook(y.Post),
	}
}

// mapHook converts yamlHookAction slice to domain Hook.
func mapHook(actions []yamlHookAction) workflow.Hook {
	if len(actions) == 0 {
		return nil
	}
	hook := make(workflow.Hook, len(actions))
	for i, a := range actions {
		hook[i] = workflow.HookAction{
			Log:     a.Log,
			Command: a.Command,
		}
	}
	return hook
}

// mapTransitions converts yamlTransition slice to domain Transitions.
func mapTransitions(transitions []yamlTransition) workflow.Transitions {
	if len(transitions) == 0 {
		return nil
	}
	result := make(workflow.Transitions, len(transitions))
	for i, t := range transitions {
		result[i] = workflow.Transition{
			When: t.When,
			Goto: t.Goto,
		}
	}
	return result
}

// parseDuration parses a duration string like "30s", "2m", "1h".
// Also supports integer-only strings as seconds.
func parseDuration(s string) (time.Duration, error) {
	// Try standard Go duration format
	d, parseErr := time.ParseDuration(s)
	if parseErr == nil {
		return d, nil
	}

	// Try as plain integer (seconds)
	secs, integerErr := strconv.ParseInt(s, 10, 64)
	if integerErr == nil {
		const nanosecondsPerSecond = int64(time.Second)
		if secs > math.MaxInt64/nanosecondsPerSecond || secs < math.MinInt64/nanosecondsPerSecond {
			return 0, fmt.Errorf("integer seconds %q exceed time.Duration range", s)
		}
		return time.Duration(secs) * time.Second, nil
	}

	return 0, fmt.Errorf("parsing duration %q: %w", s, parseErr)
}

// mapTemplate converts yamlTemplate to domain Template.
func mapTemplate(filePath string, y *yamlTemplate) (*workflow.Template, error) {
	t := &workflow.Template{
		Name:       y.Name,
		Parameters: mapTemplateParams(y.Parameters),
		States:     make(map[string]*workflow.Step),
	}

	// Map states
	for name := range y.States.Steps {
		step := y.States.Steps[name]
		domainStep, err := mapStep(filePath, name, &step)
		if err != nil {
			return nil, err
		}
		t.States[name] = domainStep
	}

	// Validate template
	if err := t.Validate(); err != nil {
		return nil, NewParseError(filePath, "template", err.Error())
	}

	return t, nil
}

// mapTemplateParams converts yamlTemplateParam slice to domain.
func mapTemplateParams(params []yamlTemplateParam) []workflow.TemplateParam {
	result := make([]workflow.TemplateParam, len(params))
	for i, p := range params {
		result[i] = workflow.TemplateParam{
			Name:     p.Name,
			Required: p.Required,
			Default:  p.Default,
		}
	}
	return result
}

// mapTemplateRef converts use_template + parameters to WorkflowTemplateRef.
func mapTemplateRef(useTemplate string, parameters map[string]any) *workflow.WorkflowTemplateRef {
	if useTemplate == "" {
		return nil
	}
	return &workflow.WorkflowTemplateRef{
		TemplateName: useTemplate,
		Parameters:   parameters,
	}
}

// mapCallWorkflowFlat converts flat yamlStep fields to domain CallWorkflowConfig.
func mapCallWorkflowFlat(y *yamlStep) *workflow.CallWorkflowConfig {
	if y.Workflow == "" {
		return nil
	}

	// Convert CallInputs (map[string]any) to map[string]string for CallWorkflowConfig
	inputs := make(map[string]string, len(y.CallInputs))
	for k, v := range y.CallInputs {
		if s, ok := v.(string); ok {
			inputs[k] = s
		} else {
			// Non-string values should not appear in call_workflow inputs (only string templates)
			// This is a YAML validation error, but we'll convert to string for robustness
			inputs[k] = fmt.Sprintf("%v", v)
		}
	}

	return &workflow.CallWorkflowConfig{
		Workflow: y.Workflow,
		Inputs:   inputs,
		Outputs:  y.CallOutputs,
		// Timeout is handled separately via step.Timeout
	}
}

// mapAgentConfigFlat maps flat agent fields from yamlStep to AgentConfig.
// Returns nil if no agent provider is specified.
func mapAgentConfigFlat(y *yamlStep) *workflow.AgentConfig {
	if y.Provider == "" {
		return nil
	}
	return &workflow.AgentConfig{
		Provider:     y.Provider,
		Prompt:       y.Prompt,
		PromptFile:   y.PromptFile,
		Options:      y.Options,
		Mode:         y.Mode,
		SystemPrompt: y.SystemPrompt,
		Role:         y.Role,
		Conversation: mapConversationConfig(y.Conversation),
		OutputFormat: workflow.OutputFormat(y.OutputFormat),
		Eval:         mapAgentEvaluationCriteria(y.Eval),
		// Timeout is handled separately via step.Timeout
	}
}

func mapAgentEvaluationCriteria(y *yamlAgentEvaluationCriteria) *workflow.AgentEvaluationCriteria {
	if y == nil {
		return nil
	}

	return &workflow.AgentEvaluationCriteria{
		Judge:     y.Judge,
		Criteria:  y.Criteria,
		Threshold: y.Threshold,
	}
}

// mapMCPProxy converts yamlMCPProxy to domain MCPProxyConfig.
// Applies intercept_builtins=true default when the pointer is nil and enable=true.
// Returns nil when the input is nil (no mcp_proxy block in YAML).
func mapMCPProxy(y *yamlMCPProxy) (*workflow.MCPProxyConfig, error) {
	if y == nil {
		var absentProxy *workflow.MCPProxyConfig
		return absentProxy, nil
	}

	// Determine InterceptBuiltins value.
	// Default: true when Enable=true and the field was absent (nil pointer).
	// When Enable=false or when an explicit value was provided, use it as-is.
	interceptBuiltins := false
	if y.InterceptBuiltins != nil {
		interceptBuiltins = *y.InterceptBuiltins
	} else if y.Enable {
		interceptBuiltins = true
	}

	// Map plugin_tools slice.
	var pluginTools []workflow.PluginToolExpose
	if len(y.PluginTools) > 0 {
		pluginTools = make([]workflow.PluginToolExpose, len(y.PluginTools))
		for i, pt := range y.PluginTools {
			pluginTools[i] = workflow.PluginToolExpose{
				Plugin: pt.Plugin,
				Expose: pt.Expose,
			}
		}
	}

	return &workflow.MCPProxyConfig{
		Enable:            y.Enable,
		InterceptBuiltins: interceptBuiltins,
		PluginTools:       pluginTools,
	}, nil
}

// mapConversationConfig converts yamlConversationConfig to domain ConversationConfig.
func mapConversationConfig(y *yamlConversationConfig) *workflow.ConversationConfig {
	if y == nil {
		return nil
	}
	return &workflow.ConversationConfig{
		ContinueFrom: y.ContinueFrom,
		Session:      y.Session,
	}
}

// mapSkillRefs converts a polymorphic []any from YAML into []workflow.SkillReference.
// Each element is either a string (name-based) or map[string]any with a "path" key (path-based).
func mapSkillRefs(skills []any) ([]workflow.SkillReference, error) {
	if len(skills) == 0 {
		var noSkillRefs []workflow.SkillReference
		return noSkillRefs, nil
	}
	refs := make([]workflow.SkillReference, 0, len(skills))
	for i, elem := range skills {
		switch v := elem.(type) {
		case string:
			if v == "" {
				return nil, fmt.Errorf("skill[%d]: empty skill name", i)
			}
			refs = append(refs, workflow.SkillReference{Name: v})
		case map[string]any:
			pathVal, ok := v["path"]
			if !ok {
				return nil, fmt.Errorf("skill[%d]: map must have 'path' key", i)
			}
			pathStr, ok := pathVal.(string)
			if !ok || pathStr == "" {
				return nil, fmt.Errorf("skill[%d]: path must be a non-empty string", i)
			}
			refs = append(refs, workflow.SkillReference{Path: pathStr})
		default:
			return nil, fmt.Errorf("skill[%d]: invalid type", i)
		}
	}
	return refs, nil
}

// normalizeOnFailure normalizes on_failure to a step name string.
// Accepts a named terminal reference (string) or an inline error object (map).
func normalizeOnFailure(filePath, stepName string, onFailure any) (string, error) {
	if onFailure == nil {
		const noFailureTarget = ""
		return noFailureTarget, nil
	}

	if s, ok := onFailure.(string); ok {
		return s, nil
	}

	obj, ok := onFailure.(map[string]any)
	if !ok {
		return "", NewParseError(filePath, "states."+stepName+".on_failure", "must be a string or object")
	}

	if err := validateInlineErrorObject(filePath, stepName, obj); err != nil {
		return "", err
	}

	return "__inline_error_" + stepName, nil
}

// synthesizeInlineErrorTerminal creates a terminal yamlStep from an inline error object.
// It extracts the message and optional status fields to build the synthesized terminal definition.
func synthesizeInlineErrorTerminal(stepName string, inlineError map[string]any) (*yamlStep, error) {
	msgVal := inlineError["message"]
	// Type-assertion is defensive; validateInlineErrorObject already validated this field.
	msg, ok := msgVal.(string)
	if !ok {
		return nil, fmt.Errorf("step %s: on_failure.message must be a string", stepName)
	}

	// FR-004: extract status (integer exit code); default to 1 when omitted.
	// YAML unmarshals integers as int; JSON round-trips may produce float64.
	exitCode := 1
	if statusVal, exists := inlineError["status"]; exists && statusVal != nil {
		switch v := statusVal.(type) {
		case int:
			exitCode = v
		case float64:
			exitCode = int(v)
		}
	}

	return &yamlStep{
		Type:     "terminal",
		Status:   "failure",
		Message:  msg,
		ExitCode: exitCode,
	}, nil
}

// validateInlineErrorObject validates the inline error object fields.
// It ensures the required message field is present and non-empty.
func validateInlineErrorObject(filePath, stepName string, obj map[string]any) error {
	msg, exists := obj["message"]
	if !exists {
		return NewParseError(filePath, "states."+stepName+".on_failure.message", "required field missing")
	}

	msgStr, ok := msg.(string)
	if !ok || msgStr == "" {
		return NewParseError(filePath, "states."+stepName+".on_failure.message", "must be a non-empty string")
	}

	return nil
}

// mapRequirements maps the `requires:` block; an absent block gives no requirement.
func mapRequirements(y *yamlRequirements) workflow.Requirements {
	if y == nil {
		return workflow.Requirements{}
	}
	return workflow.Requirements{Plugins: y.Plugins, AgentPlugins: y.AgentPlugins}
}
