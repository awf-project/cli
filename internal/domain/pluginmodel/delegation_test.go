package pluginmodel_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQualifiedOperationAcceptsNestedOperationNamesAndRejectsMalformedAddresses(t *testing.T) {
	valid := []struct {
		address   string
		plugin    string
		operation string
	}{
		{address: "publisher.publish", plugin: "publisher", operation: "publish"},
		{address: "content-tools.document.render", plugin: "content-tools", operation: "document.render"},
	}

	for _, tt := range valid {
		t.Run(tt.address, func(t *testing.T) {
			operation, err := pluginmodel.ParseQualifiedOperation(tt.address)
			require.NoError(t, err)
			assert.Equal(t, tt.plugin, operation.Plugin)
			assert.Equal(t, tt.operation, operation.Operation)
			assert.Equal(t, tt.address, operation.String())
		})
	}

	invalid := []string{
		"",
		"publisher",
		".publish",
		"publisher.",
		"publisher..render",
		"Publisher.publish",
		"publisher.   ",
	}

	for _, address := range invalid {
		t.Run("reject_"+address, func(t *testing.T) {
			_, err := pluginmodel.ParseQualifiedOperation(address)
			assert.Error(t, err)
		})
	}
}

func TestDelegationChainRejectsDirectAndIndirectCycles(t *testing.T) {
	root := pluginmodel.DelegationNode{Plugin: "origin", Operation: "start"}
	chain := pluginmodel.NewDelegationChain(root)

	_, err := chain.Extend(pluginmodel.DelegationNode{Plugin: "origin", Operation: "other"})
	assert.Error(t, err)

	chain, err = chain.Extend(pluginmodel.DelegationNode{Plugin: "middle", Operation: "process"})
	require.NoError(t, err)
	chain, err = chain.Extend(pluginmodel.DelegationNode{Plugin: "target", Operation: "finish"})
	require.NoError(t, err)

	for _, plugin := range []string{"origin", "middle", "target"} {
		t.Run(plugin, func(t *testing.T) {
			_, extendErr := chain.Extend(pluginmodel.DelegationNode{
				Plugin:    plugin,
				Operation: "different-operation",
			})
			assert.Error(t, extendErr)
		})
	}
}

func TestDelegationChainExtensionDoesNotMutateParent(t *testing.T) {
	root := pluginmodel.DelegationNode{Plugin: "origin", Operation: "start"}
	parent := pluginmodel.NewDelegationChain(root)
	middleNode := pluginmodel.DelegationNode{Plugin: "middle", Operation: "process"}
	var err error
	parent, err = parent.Extend(middleNode)
	require.NoError(t, err)
	parentNode := pluginmodel.DelegationNode{Plugin: "parent", Operation: "process"}
	parent, err = parent.Extend(parentNode)
	require.NoError(t, err)

	leftNode := pluginmodel.DelegationNode{Plugin: "left", Operation: "process"}
	left, err := parent.Extend(leftNode)
	require.NoError(t, err)
	rightNode := pluginmodel.DelegationNode{Plugin: "right", Operation: "process"}
	right, err := parent.Extend(rightNode)
	require.NoError(t, err)

	parentTail, ok := parent.Tail()
	require.True(t, ok)
	assert.Equal(t, parentNode, parentTail)
	leftTail, ok := left.Tail()
	require.True(t, ok)
	assert.Equal(t, leftNode, leftTail)
	rightTail, ok := right.Tail()
	require.True(t, ok)
	assert.Equal(t, rightNode, rightTail)

	leftWithRight, err := left.Extend(rightNode)
	require.NoError(t, err)
	leftWithRightTail, ok := leftWithRight.Tail()
	require.True(t, ok)
	assert.Equal(t, rightNode, leftWithRightTail)

	leftTail, ok = left.Tail()
	require.True(t, ok)
	assert.Equal(t, leftNode, leftTail)
	rightTail, ok = right.Tail()
	require.True(t, ok)
	assert.Equal(t, rightNode, rightTail)
}

func TestDelegationScopeContextStoresOnlyOpaqueID(t *testing.T) {
	parent := context.Background()
	scope, ok := pluginmodel.DelegationScopeFromContext(parent)
	assert.False(t, ok)
	assert.Zero(t, scope)

	firstID := pluginmodel.DelegationScopeID("host-scope-1")
	first := pluginmodel.WithDelegationScope(parent, firstID)
	actual, ok := pluginmodel.DelegationScopeFromContext(first)
	require.True(t, ok)
	assert.Equal(t, firstID, actual)

	_, ok = pluginmodel.DelegationScopeFromContext(parent)
	assert.False(t, ok)

	secondID := pluginmodel.DelegationScopeID("host-scope-2")
	second := pluginmodel.WithDelegationScope(first, secondID)
	actual, ok = pluginmodel.DelegationScopeFromContext(second)
	require.True(t, ok)
	assert.Equal(t, secondID, actual)
	actual, ok = pluginmodel.DelegationScopeFromContext(first)
	require.True(t, ok)
	assert.Equal(t, firstID, actual)

	retrievalType := reflect.TypeOf(pluginmodel.DelegationScopeFromContext)
	require.Equal(t, 2, retrievalType.NumOut())
	assert.Equal(t, reflect.TypeOf(pluginmodel.DelegationScopeID("")), retrievalType.Out(0))
	assert.Equal(t, reflect.TypeOf(false), retrievalType.Out(1))
}
