package ports

import (
	"context"
	"errors"
)

var (
	ErrAgentEvaluationInvalidRequest   = errors.New("agent evaluation request is invalid")
	ErrAgentEvaluationProviderNotFound = errors.New("agent evaluation provider not found")
	ErrAgentEvaluationProviderFailed   = errors.New("agent evaluation provider failed")
)

type AgentEvaluationRequest struct {
	Prompt   string
	Provider string
	Options  map[string]any
}

type AgentEvaluationResult struct {
	Output          string
	Response        map[string]any
	Provider        string
	Model           string
	Tokens          int
	TokensEstimated bool
}

type AgentEvaluator interface {
	Evaluate(context.Context, AgentEvaluationRequest) (*AgentEvaluationResult, error)
}
