package pluginmodel

import (
	"context"
	"errors"
	"strings"
)

var (
	errInvalidQualifiedOperation = errors.New("invalid qualified operation")
	errDelegationCycle           = errors.New("delegation cycle")
)

type QualifiedOperation struct {
	Plugin    string
	Operation string
}

func ParseQualifiedOperation(address string) (QualifiedOperation, error) {
	plugin, operation, found := strings.Cut(address, ".")
	if !found {
		return QualifiedOperation{}, errInvalidQualifiedOperation
	}

	qualified := QualifiedOperation{Plugin: plugin, Operation: operation}
	if err := validateQualifiedOperation(qualified); err != nil {
		return QualifiedOperation{}, err
	}

	return qualified, nil
}

func (operation QualifiedOperation) String() string {
	return operation.Plugin + "." + operation.Operation
}

func validateQualifiedOperation(operation QualifiedOperation) error {
	if !namePattern.MatchString(operation.Plugin) {
		return errInvalidQualifiedOperation
	}

	for _, segment := range strings.Split(operation.Operation, ".") {
		if strings.TrimSpace(segment) == "" {
			return errInvalidQualifiedOperation
		}
	}

	return nil
}

type DelegationNode struct {
	Plugin    string
	Operation string
}

type DelegationChain struct {
	nodes []DelegationNode
}

func NewDelegationChain(node DelegationNode) DelegationChain {
	return DelegationChain{nodes: []DelegationNode{node}}
}

func (chain DelegationChain) Extend(node DelegationNode) (DelegationChain, error) {
	for _, existing := range chain.nodes {
		if existing.Plugin == node.Plugin {
			return DelegationChain{}, errDelegationCycle
		}
	}

	nodes := make([]DelegationNode, len(chain.nodes)+1)
	copy(nodes, chain.nodes)
	nodes[len(chain.nodes)] = node

	return DelegationChain{nodes: nodes}, nil
}

func (chain DelegationChain) Tail() (DelegationNode, bool) {
	if len(chain.nodes) == 0 {
		return DelegationNode{}, false
	}

	return chain.nodes[len(chain.nodes)-1], true
}

type DelegationScopeID string

type delegationScopeContextKey struct{}

func WithDelegationScope(ctx context.Context, id DelegationScopeID) context.Context {
	return context.WithValue(ctx, delegationScopeContextKey{}, id)
}

func DelegationScopeFromContext(ctx context.Context) (DelegationScopeID, bool) {
	id, ok := ctx.Value(delegationScopeContextKey{}).(DelegationScopeID)
	return id, ok
}
