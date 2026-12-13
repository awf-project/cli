package contract

import "strings"

const (
	OperationSend   = "notifier.send"
	OperationUpdate = "notifier.update"
	OperationReact  = "notifier.react"
	OperationUpload = "notifier.upload"
)

type Defaults struct {
	Backend string
	Channel string
}

type Contract struct {
	Name    string
	Inputs  map[string]Input
	Outputs []string
}

type Input struct {
	Type       string
	Required   bool
	Default    any
	Validation string
}

func Contracts(defaults Defaults) []Contract {
	backendRequired := strings.TrimSpace(defaults.Backend) == ""
	backend := Input{
		Type:       "string",
		Required:   backendRequired,
		Validation: "delegation-target",
	}
	if !backendRequired {
		backend.Default = defaults.Backend
	}

	channelRequired := strings.TrimSpace(defaults.Channel) == ""
	channel := Input{Type: "string", Required: channelRequired}
	if !channelRequired {
		channel.Default = defaults.Channel
		channel.Validation = "nonblank"
	}

	requiredString := Input{Type: "string", Required: true}
	optionalString := Input{Type: "string"}

	return []Contract{
		{
			Name: OperationSend,
			Inputs: map[string]Input{
				"backend": backend, "channel": channel, "text": requiredString,
				"rich": {Type: "object"}, "thread_id": optionalString,
			},
			Outputs: []string{"message_id", "channel"},
		},
		{
			Name: OperationUpdate,
			Inputs: map[string]Input{
				"backend": backend, "channel": channel, "message_id": requiredString,
				"text": requiredString, "rich": {Type: "object"},
			},
			Outputs: []string{"message_id"},
		},
		{
			Name: OperationReact,
			Inputs: map[string]Input{
				"backend": backend, "channel": channel, "message_id": requiredString,
				"emoji": requiredString,
			},
			Outputs: []string{"ok"},
		},
		{
			Name: OperationUpload,
			Inputs: map[string]Input{
				"backend": backend, "channel": channel, "filename": requiredString,
				"content": requiredString, "title": optionalString,
			},
			Outputs: []string{"file_id", "permalink"},
		},
	}
}
