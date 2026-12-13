package contract

import (
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotifierContractDependsOnlyOnStandardLibrary(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f",
		"{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}", ".")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	assert.Empty(t, strings.Fields(string(output)), "Notifier contract must use only standard-library dependencies")
}

func TestNotifierContractPreservesCanonicalSchemas(t *testing.T) {
	requiredString := Input{Type: "string", Required: true}
	optionalString := Input{Type: "string"}
	tests := []struct {
		name    string
		inputs  map[string]Input
		outputs []string
	}{
		{
			name: OperationSend,
			inputs: map[string]Input{
				"backend": {Type: "string", Required: true, Validation: "delegation-target"},
				"channel": {Type: "string", Required: true},
				"text":    requiredString, "rich": {Type: "object"}, "thread_id": optionalString,
			},
			outputs: []string{"message_id", "channel"},
		},
		{
			name: OperationUpdate,
			inputs: map[string]Input{
				"backend":    {Type: "string", Required: true, Validation: "delegation-target"},
				"channel":    {Type: "string", Required: true},
				"message_id": requiredString, "text": requiredString, "rich": {Type: "object"},
			},
			outputs: []string{"message_id"},
		},
		{
			name: OperationReact,
			inputs: map[string]Input{
				"backend":    {Type: "string", Required: true, Validation: "delegation-target"},
				"channel":    {Type: "string", Required: true},
				"message_id": requiredString, "emoji": requiredString,
			},
			outputs: []string{"ok"},
		},
		{
			name: OperationUpload,
			inputs: map[string]Input{
				"backend":  {Type: "string", Required: true, Validation: "delegation-target"},
				"channel":  {Type: "string", Required: true},
				"filename": requiredString, "content": requiredString, "title": optionalString,
			},
			outputs: []string{"file_id", "permalink"},
		},
	}

	contracts := Contracts(Defaults{})
	require.Len(t, contracts, len(tests))
	for i, test := range tests {
		assert.Equal(t, Contract{Name: test.name, Inputs: test.inputs, Outputs: test.outputs}, contracts[i])
	}

	withDefaults := Contracts(Defaults{Backend: "recording", Channel: "alerts"})
	for _, contract := range withDefaults {
		assert.Equal(t, Input{Type: "string", Default: "recording", Validation: "delegation-target"}, contract.Inputs["backend"])
		assert.Equal(t, Input{Type: "string", Default: "alerts", Validation: "nonblank"}, contract.Inputs["channel"])
	}

	contracts[0].Inputs["text"] = Input{Type: "mutated"}
	contracts[0].Outputs[0] = "mutated"
	fresh := Contracts(Defaults{})
	assert.Equal(t, requiredString, fresh[0].Inputs["text"])
	assert.Equal(t, []string{"message_id", "channel"}, fresh[0].Outputs)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owned := Contracts(Defaults{})
			owned[0].Inputs["text"] = Input{Type: "goroutine-owned"}
			owned[0].Outputs[0] = "goroutine-owned"
		}()
	}
	wg.Wait()
	assert.Equal(t, requiredString, Contracts(Defaults{})[0].Inputs["text"])
}
