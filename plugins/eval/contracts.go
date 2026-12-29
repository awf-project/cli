package eval

import (
	"context"
	"errors"
)

var errInvalidEvaluationInput = errors.New("invalid evaluation input")

type compositeChildDispatcher func(context.Context, string, map[string]any) (map[string]any, error)

type compositeChild struct {
	Operation string
	Inputs    map[string]any
}
