package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
)

const opencodeConfigContentEnv = "OPENCODE_CONFIG_CONTENT"

// openCodePermissionRule is one entry of opencode's permission block: a tool (or "*")
// mapped either to an action or to an ordered list of pattern rules.
type openCodePermissionRule struct {
	key      string
	action   string
	patterns []openCodePermissionRule
}

// parseOpenCodePermissions reads the `permissions` option. opencode applies the last rule
// that matches, so order is policy; YAML mappings lose their order once decoded, hence a
// list of one-key mappings at each level, or a single action for every tool.
func parseOpenCodePermissions(value any) ([]openCodePermissionRule, error) {
	if action, ok := value.(string); ok {
		if !isOpenCodePermissionAction(action) {
			return nil, errors.New("permissions must be allow, ask, deny or a list of rules")
		}
		return []openCodePermissionRule{{key: "*", action: action}}, nil
	}
	rules, err := parseOpenCodePermissionList(value, "permissions")
	if err != nil {
		return nil, err
	}
	for _, rule := range rules {
		if len(rule.patterns) > 0 {
			if err := checkOpenCodePatterns(rule); err != nil {
				return nil, err
			}
		}
	}
	return rules, nil
}

func parseOpenCodePermissionList(value any, path string) ([]openCodePermissionRule, error) {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return nil, fmt.Errorf("%s must be a non-empty list of one-key mappings, such as `- edit: deny`", path)
	}
	rules := make([]openCodePermissionRule, 0, len(items))
	seen := make(map[string]bool, len(items))
	for index, item := range items {
		entry, ok := item.(map[string]any)
		if !ok || len(entry) != 1 {
			return nil, fmt.Errorf("%s[%d] must be a mapping with exactly one key", path, index)
		}
		for key, ruleValue := range entry {
			if seen[key] {
				return nil, fmt.Errorf("%s lists %q twice", path, key)
			}
			seen[key] = true
			rule, err := parseOpenCodePermissionRule(key, ruleValue, fmt.Sprintf("%s[%d].%s", path, index, key))
			if err != nil {
				return nil, err
			}
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

func parseOpenCodePermissionRule(key string, value any, path string) (openCodePermissionRule, error) {
	if action, ok := value.(string); ok {
		if !isOpenCodePermissionAction(action) {
			return openCodePermissionRule{}, fmt.Errorf("%s must be allow, ask or deny", path)
		}
		return openCodePermissionRule{key: key, action: action}, nil
	}
	if _, ok := value.([]any); !ok {
		return openCodePermissionRule{}, fmt.Errorf("%s must be allow, ask, deny or a list of pattern rules", path)
	}
	patterns, err := parseOpenCodePermissionList(value, path)
	if err != nil {
		return openCodePermissionRule{}, err
	}
	return openCodePermissionRule{key: key, patterns: patterns}, nil
}

// openCodeActionOnlyTools take a single action in opencode, never pattern rules.
var openCodeActionOnlyTools = map[string]bool{"question": true, "websearch": true, "doom_loop": true}

func checkOpenCodePatterns(rule openCodePermissionRule) error {
	if openCodeActionOnlyTools[rule.key] {
		return fmt.Errorf("permissions.%s must be allow, ask or deny", rule.key)
	}
	for _, pattern := range rule.patterns {
		if len(pattern.patterns) > 0 {
			return fmt.Errorf("permissions.%s.%s must be allow, ask or deny", rule.key, pattern.key)
		}
	}
	return nil
}

func isOpenCodePermissionAction(action string) bool {
	switch action {
	case "allow", "ask", "deny":
		return true
	default:
		return false
	}
}

// marshalOpenCodePermissions writes the rules as a JSON object in the order they were given.
func marshalOpenCodePermissions(rules []openCodePermissionRule) (json.RawMessage, error) {
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	for index, rule := range rules {
		if index > 0 {
			buffer.WriteByte(',')
		}
		key, err := json.Marshal(rule.key)
		if err != nil {
			return nil, fmt.Errorf("permission key %q: %w", rule.key, err)
		}
		buffer.Write(key)
		buffer.WriteByte(':')
		var value []byte
		if len(rule.patterns) > 0 {
			value, err = marshalOpenCodePermissions(rule.patterns)
		} else {
			value, err = json.Marshal(rule.action)
		}
		if err != nil {
			return nil, fmt.Errorf("permission %q: %w", rule.key, err)
		}
		buffer.Write(value)
	}
	buffer.WriteByte('}')
	return buffer.Bytes(), nil
}

// withOpenCodePermissionConfig returns options whose provider environment carries the step's
// permission rules in OPENCODE_CONFIG_CONTENT, both globally and on the step's agent: opencode
// appends an agent's own rules after the global ones, so a project agent allowing a tool would
// otherwise outrank the step. Any inline configuration already set is kept.
func withOpenCodePermissionConfig(options map[string]any) (map[string]any, error) {
	value, ok := options["permissions"]
	if !ok {
		return options, nil
	}
	rules, err := parseOpenCodePermissions(value)
	if err != nil {
		return nil, err
	}
	agent, _ := getStringOption(options, "agent")
	permission, err := marshalOpenCodePermissions(rules)
	if err != nil {
		return nil, fmt.Errorf("opencode permissions: %w", err)
	}

	env, err := cliProviderEnv(options)
	if err != nil {
		return nil, err
	}
	existing, inherited := env[opencodeConfigContentEnv]
	if !inherited {
		existing = os.Getenv(opencodeConfigContentEnv)
	}
	content, err := mergeOpenCodePermissionConfig(existing, agent, permission)
	if err != nil {
		return nil, err
	}

	runEnv := make(map[string]string, len(env)+1)
	maps.Copy(runEnv, env)
	runEnv[opencodeConfigContentEnv] = string(content)

	runOptions := make(map[string]any, len(options)+1)
	maps.Copy(runOptions, options)
	runOptions[cliProviderEnvOptionKey] = runEnv
	return runOptions, nil
}

// mergeOpenCodePermissionConfig sets the global permission block and the agent's permission
// block in an inline opencode configuration, leaving every other setting as it was.
func mergeOpenCodePermissionConfig(existing, agent string, permission json.RawMessage) ([]byte, error) {
	config := map[string]json.RawMessage{}
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &config); err != nil {
			return nil, fmt.Errorf("%s is not a JSON object: %w", opencodeConfigContentEnv, err)
		}
		// json.Unmarshal turns a JSON null into a nil map, which would panic on assignment.
		if config == nil {
			return nil, fmt.Errorf("%s is not a JSON object: got null", opencodeConfigContentEnv)
		}
	}
	config["permission"] = permission

	agents := map[string]json.RawMessage{}
	if raw, ok := config["agent"]; ok {
		if err := json.Unmarshal(raw, &agents); err != nil {
			return nil, fmt.Errorf("%s agent is not a JSON object: %w", opencodeConfigContentEnv, err)
		}
		if agents == nil {
			return nil, fmt.Errorf("%s agent is not a JSON object: got null", opencodeConfigContentEnv)
		}
	}
	agentConfig := map[string]json.RawMessage{}
	if raw, ok := agents[agent]; ok {
		if err := json.Unmarshal(raw, &agentConfig); err != nil {
			return nil, fmt.Errorf("%s agent %q is not a JSON object: %w", opencodeConfigContentEnv, agent, err)
		}
		if agentConfig == nil {
			return nil, fmt.Errorf("%s agent %q is not a JSON object: got null", opencodeConfigContentEnv, agent)
		}
	}
	agentConfig["permission"] = permission

	var err error
	if agents[agent], err = json.Marshal(agentConfig); err != nil {
		return nil, fmt.Errorf("agent %q configuration: %w", agent, err)
	}
	if config["agent"], err = json.Marshal(agents); err != nil {
		return nil, fmt.Errorf("agent configuration: %w", err)
	}
	content, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", opencodeConfigContentEnv, err)
	}
	return content, nil
}
