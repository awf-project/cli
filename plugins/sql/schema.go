package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/sql/contract"
)

func operationNames(defaults contract.Defaults) []string {
	descriptors := contract.Contracts(defaults)
	names := make([]string, len(descriptors))
	for i, descriptor := range descriptors {
		names[i] = strings.TrimPrefix(descriptor.Name, "sql.")
	}
	return names
}

func operationSchema(name string, defaults contract.Defaults) (sdk.OperationMeta, bool) {
	for _, descriptor := range contract.Contracts(defaults) {
		if descriptor.Name != "sql."+name {
			continue
		}

		meta := sdk.OperationMeta{
			MetadataAvailable: true,
			Inputs:            make([]sdk.InputMeta, 0, len(descriptor.Inputs)),
			Outputs:           make([]sdk.OutputMeta, len(descriptor.Outputs)),
		}
		for _, key := range slices.Sorted(maps.Keys(descriptor.Inputs)) {
			field := descriptor.Inputs[key]
			input := sdk.InputMeta{
				Name:       key,
				Type:       field.Type,
				Required:   field.Required,
				Validation: field.Validation,
			}
			// AWF v0.13.0 reads RPC defaults as strings. Normalize applies
			// typed defaults after the host validates the optional inputs.
			if _, isString := field.Default.(string); isString {
				data, err := json.Marshal(field.Default)
				if err != nil {
					return sdk.OperationMeta{}, false
				}
				input.Default = string(data)
				input.HasDefault = true
			}
			meta.Inputs = append(meta.Inputs, input)
		}
		for i, output := range descriptor.Outputs {
			meta.Outputs[i].Name = output
		}
		return meta, true
	}
	return sdk.OperationMeta{}, false
}
