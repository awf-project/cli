package schema

import (
	"errors"
	"fmt"
	"slices"
)

type EditOperation string

const (
	EditSet    EditOperation = "set"
	EditRename EditOperation = "rename"
	EditRemove EditOperation = "remove"
)

type Edit struct {
	Path      string
	Operation EditOperation
	Value     any
}

type MigrationRule struct {
	Source Reference
	Target Reference
	Apply  func(DocumentView) ([]Edit, []Diagnostic)
}

type MigrationPlan struct {
	Source      Reference
	Target      Reference
	Rules       []MigrationRule
	Edits       []Edit
	Diagnostics []Diagnostic
}

type MigrationPreview struct {
	Source      Reference
	Target      Reference
	Path        []Reference
	Revision    Revision
	Draft       []byte
	Diff        string
	Diagnostics []Diagnostic
}

func NewMigrationPreview(
	source Reference,
	target Reference,
	path []Reference,
	revision Revision,
	draft []byte,
	diff string,
	diagnostics []Diagnostic,
) MigrationPreview {
	return MigrationPreview{
		Source:      source,
		Target:      target,
		Path:        referencesClone(path),
		Revision:    revision,
		Draft:       bytesClone(draft),
		Diff:        diff,
		Diagnostics: diagnosticsClone(diagnostics),
	}
}

type MigrationGraph struct {
	edges map[Reference][]MigrationRule
}

func NewMigrationGraph(rules []MigrationRule) (*MigrationGraph, error) {
	edges := make(map[Reference][]MigrationRule)
	seen := make(map[migrationEdge]struct{}, len(rules))
	registered := make(map[Reference]struct{}, len(rules)*2)
	for i := range rules {
		rule := rules[i]
		if err := validateMigrationRule(&rule); err != nil {
			return nil, fmt.Errorf("invalid migration rule: %w", err)
		}
		edge := migrationEdge{source: rule.Source, target: rule.Target}
		if _, ok := seen[edge]; ok {
			return nil, fmt.Errorf("duplicate migration rule from %s to %s", rule.Source, rule.Target)
		}
		seen[edge] = struct{}{}
		registered[rule.Source] = struct{}{}
		registered[rule.Target] = struct{}{}
	}

	for i := range rules {
		rule := rules[i]
		if intermediate, ok := registeredIntermediate(&rule, registered); ok {
			return nil, fmt.Errorf(
				"invalid migration rule from %s to %s: registered intermediate version %s must be migrated through explicitly",
				rule.Source,
				rule.Target,
				intermediate,
			)
		}
		edges[rule.Source] = append(edges[rule.Source], rule)
	}

	for source := range edges {
		slices.SortFunc(edges[source], func(left, right MigrationRule) int {
			return left.Target.Version.Compare(right.Target.Version)
		})
	}
	return &MigrationGraph{edges: edges}, nil
}

func registeredIntermediate(rule *MigrationRule, registered map[Reference]struct{}) (Reference, bool) {
	var nearest Reference
	found := false
	for candidate := range registered {
		if candidate.ID != rule.Source.ID ||
			candidate.Version.Compare(rule.Source.Version) <= 0 ||
			candidate.Version.Compare(rule.Target.Version) >= 0 {
			continue
		}
		if !found || candidate.Version.Compare(nearest.Version) < 0 {
			nearest = candidate
			found = true
		}
	}
	return nearest, found
}

func (g *MigrationGraph) Path(source, target Reference) ([]MigrationRule, error) {
	if err := source.Validate(); err != nil {
		return nil, err
	}
	if err := target.Validate(); err != nil {
		return nil, err
	}
	if source == target {
		return []MigrationRule{}, nil
	}
	if g == nil {
		return nil, &MigrationUnavailableError{Source: source, Target: target}
	}

	queue := []migrationPath{{current: source}}
	visited := map[Reference]struct{}{source: {}}
	for len(queue) > 0 {
		candidate := queue[0]
		queue = queue[1:]
		for _, rule := range g.edges[candidate.current] {
			path := append(migrationRulesClone(candidate.rules), rule)
			if rule.Target == target {
				return path, nil
			}
			if _, ok := visited[rule.Target]; ok {
				continue
			}
			visited[rule.Target] = struct{}{}
			queue = append(queue, migrationPath{current: rule.Target, rules: path})
		}
	}

	return nil, &MigrationUnavailableError{Source: source, Target: target}
}

func (g *MigrationGraph) Plan(source, target Reference, document DocumentView) (MigrationPlan, error) {
	rules, err := g.Path(source, target)
	if err != nil {
		return MigrationPlan{}, err
	}

	plan := MigrationPlan{Source: source, Target: target, Rules: migrationRulesClone(rules)}
	for i := range rules {
		edits, diagnostics := rules[i].Apply(document)
		plan.Edits = slices.Concat(plan.Edits, edits)
		plan.Diagnostics = slices.Concat(plan.Diagnostics, diagnostics)
	}
	return plan, nil
}

type MigrationUnavailableError struct {
	Source Reference
	Target Reference
}

func (e *MigrationUnavailableError) Error() string {
	return "no migration path from " + e.Source.String() + " to " + e.Target.String()
}

type ManualResolutionError struct {
	Diagnostic Diagnostic
}

func (e *ManualResolutionError) Error() string {
	return "migration requires manual resolution at " + e.Diagnostic.Path
}

type migrationEdge struct {
	source Reference
	target Reference
}

type migrationPath struct {
	current Reference
	rules   []MigrationRule
}

func validateMigrationRule(rule *MigrationRule) error {
	if err := rule.Source.Validate(); err != nil {
		return err
	}
	if err := rule.Target.Validate(); err != nil {
		return err
	}
	if rule.Source.ID != rule.Target.ID {
		return errors.New("migration source and target must use the same schema ID")
	}
	if rule.Source.Version.Compare(rule.Target.Version) >= 0 {
		return errors.New("migration target version must be newer than source version")
	}
	if rule.Apply == nil {
		return errors.New("migration apply function is required")
	}
	return nil
}

func migrationRulesClone(rules []MigrationRule) []MigrationRule {
	return slices.Clone(rules)
}
