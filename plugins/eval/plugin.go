package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type EvalPlugin struct {
	sdk.BasePlugin

	mu          sync.RWMutex
	hostClient  *sdk.HostClient
	config      evaluationConfig
	scalarCache evaluationCache
}

func NewEvalPlugin() *EvalPlugin {
	return &EvalPlugin{
		BasePlugin: sdk.BasePlugin{
			PluginName:    "eval",
			PluginVersion: "1.0.0",
		},
		config: evaluationConfig{DefaultThreshold: 0.7},
	}
}

func (p *EvalPlugin) Init(ctx context.Context, config map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("initialize eval plugin: %w", err)
	}
	next := evaluationConfig{DefaultThreshold: 0.7}
	if raw, present := config["default_model"]; present {
		model, ok := raw.(string)
		model = strings.TrimSpace(model)
		if !ok || model == "" {
			return fmt.Errorf("%w: default_model", sdk.ErrInvalidInput)
		}
		next.DefaultModel = model
	}
	if raw, present := config["default_threshold"]; present {
		text, ok := raw.(string)
		text = strings.TrimSpace(text)
		if !ok || strings.Trim(text, "0123456789.eE+-") != "" {
			return fmt.Errorf("%w: default_threshold", sdk.ErrInvalidInput)
		}
		// Compare exactly before float64 rounding can hide values outside [0, 1].
		threshold, valid := new(big.Rat).SetString(text)
		if !valid || threshold.Sign() < 0 || threshold.Cmp(big.NewRat(1, 1)) > 0 {
			return fmt.Errorf("%w: default_threshold", sdk.ErrInvalidInput)
		}
		next.DefaultThreshold, _ = threshold.Float64()
	}
	p.mu.Lock()
	p.config = next
	p.mu.Unlock()
	return nil
}

func configurationThreshold(value any) (float64, error) {
	var threshold float64
	var ok bool
	if text, isText := value.(string); isText {
		var err error
		threshold, err = strconv.ParseFloat(strings.TrimSpace(text), 64)
		ok = err == nil
	} else {
		threshold, ok = numericValue(value)
	}
	if !ok || math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1 {
		return 0, errors.New("threshold must be a finite decimal between zero and one")
	}
	return threshold, nil
}

func (p *EvalPlugin) SetHostClient(host *sdk.HostClient) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.hostClient = host
}

var (
	_ sdk.Plugin                  = (*EvalPlugin)(nil)
	_ sdk.BrokerAwarePlugin       = (*EvalPlugin)(nil)
	_ sdk.OperationProvider       = (*EvalPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*EvalPlugin)(nil)
)
