package github

import (
	"slices"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

const (
	batchName                 = "github.batch"
	unknownOutcome            = "write_outcome_unknown"
	unknownOutcomeDescription = "Present only when completion of a write is uncertain."
)

// AllOperations returns fresh declarations for provider registration, validation and schema generation.
func AllOperations() []pluginmodel.OperationSchema {
	issue := viewOperation("github.get_issue", "Retrieve GitHub issue data", []string{"number", "title", "body", "state", "labels"})
	pr := viewOperation("github.get_pr", "Retrieve GitHub pull request data", []string{"number", "title", "body", "state", "headRefName", "baseRefName", "mergeable", "mergedAt", "labels"})
	return []pluginmodel.OperationSchema{
		issue, pr,
		writeOperation("github.create_pr", "Create a new GitHub pull request", map[string]pluginmodel.InputSchema{
			"title": requiredText("PR title"),
			"head":  requiredText("Head branch name"),
			"base":  requiredText("Base branch name"),
			"body":  {Type: "string", Default: "", Description: "PR description"},
			"draft": {Type: "boolean", Default: false, Description: "Create as a draft PR"},
		}, []string{"number", "url", "already_exists"}),
		writeOperation("github.create_issue", "Create a new GitHub issue", map[string]pluginmodel.InputSchema{
			"title":     requiredText("Issue title"),
			"body":      {Type: "string", Default: "", Description: "Issue description"},
			"labels":    stringList("Labels to add", false),
			"assignees": stringList("Usernames to assign", false),
		}, []string{"number", "url"}),
		writeOperation("github.add_labels", "Add labels to a GitHub issue or PR", map[string]pluginmodel.InputSchema{
			"number": positiveInput("Issue or PR number", true),
			"labels": stringList("Labels to add", true),
		}, []string{"labels"}),
		{
			Name: "github.list_comments", PluginName: "github", Description: "List comments on a GitHub issue or PR",
			Inputs: map[string]pluginmodel.InputSchema{
				"number": positiveInput("Issue or PR number", true),
				"repo":   repositoryInput(),
				"limit":  positiveInput("Maximum number of comments to return", false),
			},
			Outputs: []string{"comments", "total"},
			OutputSchemas: []pluginmodel.OutputSchema{
				{Name: "comments", Type: "array", Description: "Comment objects", Constraints: objectItems(nil, nil)},
				{Name: "total", Type: "integer", Description: "Number of comments before applying the limit"},
			},
		},
		writeOperation("github.add_comment", "Add a comment to a GitHub issue or PR", map[string]pluginmodel.InputSchema{
			"number": positiveInput("Issue or PR number", true),
			"body":   requiredText("Comment body text"),
		}, []string{"comment_id", "url"}),
		batchOperation(),
	}
}

func repositoryInput() pluginmodel.InputSchema {
	return pluginmodel.InputSchema{Type: "string", Description: "Repository (owner/repo format, auto-detected if omitted)"}
}

func requiredText(description string) pluginmodel.InputSchema {
	return pluginmodel.InputSchema{Type: "string", Required: true, Description: description, Validation: "nonblank"}
}

func positiveInput(description string, required bool) pluginmodel.InputSchema {
	return pluginmodel.InputSchema{Type: "integer", Required: required, Description: description, Constraints: []pluginmodel.Constraint{
		{Name: "positive_integer", Value: true}, {Name: "decimal_string", Value: true},
	}}
}

func stringList(description string, required bool) pluginmodel.InputSchema {
	input := pluginmodel.InputSchema{Type: "array", Required: required, Description: description, Constraints: []pluginmodel.Constraint{{Name: "nonblank_items", Value: true}}}
	if required {
		input.Constraints = append(input.Constraints, pluginmodel.Constraint{Name: "non_empty", Value: true})
	}
	return input
}

func objectItems(properties map[string]any, required []string) []pluginmodel.Constraint {
	items := map[string]any{"type": "object"}
	if properties != nil {
		items["properties"] = properties
		items["required"] = required
	}
	return []pluginmodel.Constraint{{Name: "items", Value: items}}
}

func viewOperation(name, description string, defaults []string) pluginmodel.OperationSchema {
	fields := stringList("Fields to include in output", false)
	fields.Default = defaults
	allowed := slices.Clone(defaults)
	if name == "github.get_pr" {
		allowed = append(allowed, "files")
	}
	fields.Constraints = append(fields.Constraints, pluginmodel.Constraint{Name: "non_empty", Value: true}, pluginmodel.Constraint{Name: "allowed_values", Value: allowed})
	op := pluginmodel.OperationSchema{
		Name: name, PluginName: "github", Description: description,
		Inputs: map[string]pluginmodel.InputSchema{
			"number": positiveInput("Issue or PR number", true), "repo": repositoryInput(), "fields": fields,
		},
		Outputs: slices.Clone(allowed),
	}
	for _, field := range allowed {
		output := pluginmodel.OutputSchema{Name: field, Type: "string", Description: "Returned when selected in fields"}
		switch field {
		case "number":
			output.Type = "integer"
		case "mergedAt":
			output.Constraints = []pluginmodel.Constraint{{Name: "nullable", Value: true}, {Name: "format", Value: "date-time"}}
		case "labels":
			output.Type = "array"
			output.Constraints = objectItems(nil, nil)
		case "files":
			output.Type = "array"
			output.Constraints = objectItems(map[string]any{"path": map[string]any{"type": "string"}}, []string{"path"})
		}
		output.Constraints = append(output.Constraints, pluginmodel.Constraint{Name: "required", Value: false})
		op.OutputSchemas = append(op.OutputSchemas, output)
	}
	return op
}

func writeOperation(name, description string, inputs map[string]pluginmodel.InputSchema, outputs []string) pluginmodel.OperationSchema {
	inputs["repo"] = repositoryInput()
	op := pluginmodel.OperationSchema{Name: name, PluginName: "github", Description: description, Inputs: inputs, Outputs: append(outputs, unknownOutcome)}
	for _, field := range outputs {
		op.OutputSchemas = append(op.OutputSchemas, pluginmodel.OutputSchema{Name: field, Type: "string"})
	}
	op.OutputSchemas = append(op.OutputSchemas, pluginmodel.OutputSchema{
		Name: unknownOutcome, Type: "boolean", Description: unknownOutcomeDescription,
		Constraints: []pluginmodel.Constraint{{Name: "required", Value: false}},
	})
	return op
}

func batchOperation() pluginmodel.OperationSchema {
	concurrency := positiveInput("Maximum concurrent operations", false)
	concurrency.Default = 3
	properties := map[string]any{
		"index":   map[string]any{"type": "integer"},
		"name":    map[string]any{"type": "string"},
		"status":  map[string]any{"type": "string"},
		"Success": map[string]any{"type": "boolean"},
		"Error":   map[string]any{"type": "string"},
		"Outputs": map[string]any{"type": "object", "properties": map[string]any{
			unknownOutcome: map[string]any{"type": "boolean", "description": unknownOutcomeDescription},
		}},
	}
	outputs := []string{"total", "succeeded", "failed", "cancelled", "skipped", "results"}
	op := pluginmodel.OperationSchema{
		Name: batchName, PluginName: "github", Description: "Execute multiple GitHub operations in batch",
		Inputs: map[string]pluginmodel.InputSchema{
			"operations":  {Type: "array", Required: true, Description: "Standalone operations with a name and nested inputs", Constraints: []pluginmodel.Constraint{{Name: "non_empty", Value: true}}},
			"strategy":    {Type: "string", Default: "best_effort", Description: "Execution strategy: all_succeed, any_succeed or best_effort"},
			"concurrency": concurrency,
		},
		Outputs: outputs,
	}
	for _, counter := range outputs[:len(outputs)-1] {
		op.OutputSchemas = append(op.OutputSchemas, pluginmodel.OutputSchema{Name: counter, Type: "integer"})
	}
	op.OutputSchemas = append(op.OutputSchemas, pluginmodel.OutputSchema{Name: "results", Type: "array", Description: "Results in input order", Constraints: objectItems(properties, []string{"index", "name", "status", "Success", "Outputs", "Error"})})
	return op
}
