package sdk

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthoringForms(t *testing.T) {
	data := `{"protocol":1,"workflow_versions":["1.2.0"],"capabilities":{"operations":[{"name":"send","description":"Send a message","inputs":{
 "options":{"type":"object","properties":{"label":{"type":"string","default":""},"limit":{"type":"integer","default":0}}},
 "enabled":{"type":"boolean","default":false},"nothing":{"type":"any","default":null},
 "items":{"type":"array","items":{"type":"string"},"default":[]},"headers":{"type":"object","values":{"type":"string"},"default":{}},
 "message":{"type":"string","allow_expression":true},"file":{"type":"string","deprecated":true,"replacement":"message"}
 },"exactly_one":["message","file"]}]}}`
	meta, err := ParseAuthoringMetadata([]byte(data))
	require.NoError(t, err)
	forms, err := meta.Forms("operations")
	require.NoError(t, err)
	encoded, err := json.Marshal(forms)
	require.NoError(t, err)
	require.JSONEq(t, string(meta.Capabilities["operations"]), string(encoded))
}

func TestAuthoringRejectsMalformedForms(t *testing.T) {
	for _, raw := range []string{
		`null`, `[{"name":"a","inputs":{}},{"name":"a","inputs":{}}]`,
		`[{"name":"outside.a","inputs":{}}]`,
		`[{"name":"a","inputs":{"x":{"type":"integer","default":false}}}]`,
		`[{"name":"a","inputs":{"x":{"type":"unknown"}}}]`,
		`[{"name":"a","inputs":{"x":{"type":"object","properties":{"key":{"type":"string","secret":true}},"default":{"key":"private-fixture"}}}}]`,
		`[{"name":"a","inputs":{"x":{"type":"string","secret":true}},"examples":[{"x":"private-fixture"}]}]`,
		`[{"name":"a","inputs":{},"scope":["step"]}]`,
		`[{"name":"a","inputs":{},"unknown":true}]`,
	} {
		meta := AuthoringMetadata{Protocol: 1, Capabilities: map[string]json.RawMessage{"operations": []byte(raw)}}
		_, err := meta.Forms("operations")
		require.Error(t, err, raw)
	}
}
