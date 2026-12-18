package cli

import (
	"github.com/awf-project/cli/internal/domain/workflow"
)

// Field names reference states.*.<name> and its descendants in the paired artifact.
type catalogStep struct {
	Cases               []catalogCase  `json:"cases,omitempty"`
	LoopBody            bool           `json:"loop_body"`
	ParallelBranch      bool           `json:"parallel_branch"`
	Type                string         `json:"type"`
	Aliases             []string       `json:"aliases,omitempty"`
	Label               string         `json:"label"`
	Group               string         `json:"group"`
	Description         string         `json:"description"`
	Authorable          bool           `json:"authorable"`
	Terminal            bool           `json:"terminal"`
	Fields              []string       `json:"fields"`
	Required            []string       `json:"required,omitempty"`
	ExactlyOne          []string       `json:"exactly_one,omitempty"`
	Rules               []catalogRule  `json:"rules,omitempty"`
	Routes              []catalogRoute `json:"routes"`
	RouteRequiredExcept string         `json:"route_required_except,omitempty"`
	Templates           []string       `json:"templates"`
	Selector            string         `json:"selector,omitempty"`
	InputField          string         `json:"input_field,omitempty"`
	InputAlias          string         `json:"input_alias,omitempty"`
}

// Cases specialize nested fields after a selector is resolved.
type catalogCase struct {
	When   map[string]any            `json:"when"`
	Fields map[string]map[string]any `json:"fields"`
}

type catalogRule struct {
	When    map[string]any `json:"when"`
	Require []string       `json:"require,omitempty"`
	Forbid  []string       `json:"forbid,omitempty"`
}

type catalogRoute struct {
	Field    string `json:"field"`
	Event    string `json:"event"`
	Shape    string `json:"shape"`
	Required bool   `json:"required"`
}

func actionRoutes(event string) []catalogRoute {
	return []catalogRoute{
		{"transitions", event, "first_match", false},
		{"on_success", "success", "state", false},
		{"on_failure", "failure", "state_or_inline", false},
	}
}

func actionStep(kind workflow.StepType, label, description string, templates ...string) catalogStep {
	return catalogStep{
		LoopBody: true, ParallelBranch: true, Type: string(kind), Label: label, Description: description, Group: "Actions", Authorable: true,
		Fields: []string{"description", "timeout", "hooks", "depends_on", "continue_on_error"},
		Routes: actionRoutes("success"), Templates: templates,
	}
}

func loopStep(kind workflow.StepType, label, description, source, template string) catalogStep {
	return catalogStep{
		LoopBody: true, ParallelBranch: true, Type: string(kind), Label: label, Description: description, Group: "Control", Authorable: true,
		Fields:   []string{"description", source, "max_iterations", "break_when", "timeout", "hooks", "depends_on"},
		Required: []string{source}, Templates: []string{template},
		Routes: []catalogRoute{{"body", "iteration", "sequence", true}, {"on_complete", "completion", "state", false}, {"on_failure", "failure", "state_or_inline", false}},
	}
}

func builtinCatalogSteps() []catalogStep {
	command := actionStep(workflow.StepTypeCommand, "Shell command", "Run inline shell code or a script file.",
		"type: command\ncommand: echo hello\non_success: done", "type: command\nscript_file: task.sh\non_success: done")
	command.Aliases = []string{"step"}
	command.Fields = append(command.Fields, "command", "script_file", "dir", "retry", "capture", "use_template", "parameters")
	command.ExactlyOne = []string{"command", "script_file"}
	command.Routes = actionRoutes("success_or_failure")
	command.RouteRequiredExcept = "parallel_branch"

	agent := actionStep(workflow.StepTypeAgent, "Agent", "Send a prompt to an AI provider.",
		"type: agent\nprovider: codex\nprompt: Summarize the changes")
	agent.Fields = append(agent.Fields, "dir", "provider", "prompt", "prompt_file", "options", "output_format", "mode", "system_prompt", "conversation", "role", "skills", "mcp_proxy")
	agent.Cases = providerCases()
	agent.Required = []string{"provider"}
	agent.ExactlyOne = []string{"prompt", "prompt_file"}
	agent.Rules = []catalogRule{
		{When: map[string]any{"mode": "conversation"}, Require: []string{"prompt"}, Forbid: []string{"prompt_file"}},
		{When: map[string]any{"mcp_proxy.enable": true, "mcp_proxy.intercept_builtins": false}, Require: []string{"mcp_proxy.plugin_tools"}},
	}

	operation := actionStep(workflow.StepTypeOperation, "Operation", "Invoke a named operation with typed inputs.",
		"type: operation\noperation: http.request\noperation_inputs: {method: GET, url: 'https://example.org'}")
	operation.Fields = append(operation.Fields, "operation", "operation_inputs")
	operation.Cases = operationCases()
	operation.Rules = []catalogRule{{When: map[string]any{"operation": "notify.send", "operation_inputs.backend": "webhook"}, Require: []string{"operation_inputs.webhook_url"}}}
	operation.Required = []string{"operation"}
	operation.LoopBody = false
	operation.Selector = "operation"
	operation.InputField = "operation_inputs"
	operation.InputAlias = "inputs"

	call := actionStep(workflow.StepTypeCallWorkflow, "Call workflow", "Map inputs and outputs of a child workflow.", "type: call_workflow\nworkflow: child")
	call.Fields = append(call.Fields, "workflow", "inputs", "outputs")
	call.Required = []string{"workflow"}
	call.Routes = actionRoutes("success_or_failure")

	parallel := actionStep(workflow.StepTypeParallel, "Parallel", "Run named branches concurrently and join their results.", "type: parallel\nparallel: [worker]")
	parallel.Group = "Control"
	parallel.Fields = []string{"description", "strategy", "max_concurrent", "timeout", "hooks", "depends_on"}
	parallel.Routes = append([]catalogRoute{{"parallel", "fork", "branches", true}}, parallel.Routes...)

	return []catalogStep{
		command, agent, operation, call, parallel,
		loopStep(workflow.StepTypeForEach, "For each", "Run the body for each item.", "items", "type: for_each\nitems: [one, two]\nbody: [worker]\non_complete: done"),
		loopStep(workflow.StepTypeWhile, "While", "Repeat while the expression is true.", "while", "type: while\nwhile: 'false'\nbody: [worker]\non_complete: done"),
		{
			Type: string(workflow.StepTypeTerminal), Label: "Terminal", Description: "End the workflow with a status and optional message.", Group: "Control", Authorable: true, Terminal: true,
			Fields: []string{"description", "status", "message"}, Routes: []catalogRoute{}, Templates: []string{"type: terminal\nstatus: success"},
		},
	}
}

// Refinements are scoped to catalog 1 and workflow schema 1.2.0. Defaults are
// sparse so absence, false, zero and explicit null have distinct JSON encodings.
func catalogRefinements() map[string]map[string]any {
	return map[string]map[string]any{
		"parameters":        {"requires": []string{"use_template"}},
		"dir":               {"allow_expression": true},
		"timeout":           {"default": 0, "types": []string{"integer", "duration"}, "unit": "s", "examples": []any{120, "120s"}},
		"provider":          {"choices": "providers", "allow_expression": true, "forbidden_values": []string{"custom"}},
		"operation":         {"choices": "operations"},
		"mode":              {"default": "single"},
		"status":            {"default": "success"},
		"role":              {"forbidden_substring": ".."},
		"prompt":            {"widget": "textarea", "allow_expression": true},
		"command":           {"widget": "code", "allow_expression": true},
		"message":           {"allow_expression": true},
		"continue_on_error": {"default": false},
		"strategy":          {"default": workflow.DefaultParallelStrategy},
		"max_concurrent":    {"default": 0},
		"items":             {"types": []string{"array", "string"}, "allow_expression": true},
		"max_iterations":    {"types": []string{"integer", "expression"}, "default": workflow.DefaultMaxIterations, "zero_means_default": true},
		"while":             {"format": "expression"}, "break_when": {"format": "expression"},
		"transitions.*.when":              {"format": "expression"},
		"transitions.*.goto":              {"required": true, "format": "state"},
		"conversation.continue_from":      {"format": "state"},
		"depends_on":                      {"items": "state"},
		"inputs.*":                        {"types": []string{"string"}, "allow_expression": true},
		"retry.max_attempts":              {"required": true},
		"retry.multiplier":                {"default": 2},
		"retry.jitter":                    {"default": 0},
		"retry.initial_delay":             {"types": []string{"duration", "integer"}, "unit": "s", "resolution": "ms"},
		"retry.max_delay":                 {"types": []string{"duration", "integer"}, "unit": "s", "resolution": "ms"},
		"retry.retryable_exit_codes":      {"items": "integer"},
		"skills":                          {"items": []any{"string", map[string]string{"path": "string"}}},
		"mcp_proxy.enable":                {"default": false},
		"mcp_proxy.intercept_builtins":    {"default": true},
		"mcp_proxy.plugin_tools":          {"unique_by": "plugin"},
		"mcp_proxy.plugin_tools.*.expose": {"items": "string"},
		"on_failure":                      {"types": []string{"state", "object"}, "properties": map[string]any{"status": map[string]any{"type": "string", "enum": []string{"failure", "success"}, "ignored": true}, "message": map[string]any{"type": "string", "required": true}}},
	}
}

func providerCases() []catalogCase {
	return []catalogCase{{
		When: map[string]any{"provider": "openai_compatible"},
		Fields: map[string]map[string]any{
			"options.base_url":              {"type": "string", "format": "http_url", "required_unless_env": "OPENAI_BASE_URL"},
			"options.model":                 {"type": "string", "required_unless_env": "OPENAI_MODEL"},
			"options.api_key":               {"type": "string", "secret": true, "widget": "password"},
			"options.temperature":           {"type": "number", "min": 0, "max": 2},
			"options.top_p":                 {"type": "number", "min": 0, "max": 1},
			"options.max_completion_tokens": {"type": "integer", "min": 0},
			"options.max_tokens":            {"type": "integer", "min": 0, "deprecated": true, "replacement": "options.max_completion_tokens"},
		},
	}}
}

func operationCases() []catalogCase {
	return []catalogCase{
		{When: map[string]any{"operation": "http.request"}, Fields: map[string]map[string]any{
			"operation_inputs.method":                 {"enum": []string{"GET", "POST", "PUT", "DELETE"}, "case_insensitive": true},
			"operation_inputs.headers":                {"values": "string"},
			"operation_inputs.retryable_status_codes": {"items": "integer"},
			"operation_inputs.timeout":                {"min": 1, "max": 9223372036, "unit": "s"},
		}},
		{When: map[string]any{"operation": "notify.send"}, Fields: map[string]map[string]any{
			"operation_inputs.backend":  {"enum": []string{"desktop", "webhook"}},
			"operation_inputs.priority": {"enum": []string{"low", "default", "high"}, "default": "default"},
		}},
		{When: map[string]any{"operation": "github.batch"}, Fields: map[string]map[string]any{
			"operation_inputs.strategy":            {"enum": []string{"all_succeed", "any_succeed", "best_effort"}, "default": "best_effort"},
			"operation_inputs.concurrency":         {"default": 3},
			"operation_inputs.operations":          {"items": "object"},
			"operation_inputs.operations.*.name":   {"type": "string", "required": true},
			"operation_inputs.operations.*.inputs": {"type": "object"},
		}},
	}
}
