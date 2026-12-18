package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"gopkg.in/yaml.v3"
)

const (
	rawWorkflowLockPollInterval     = 10 * time.Millisecond
	rawOperationRead                = "read"
	rawOperationCreate              = "create"
	rawOperationWrite               = "write"
	rawOperationFileSync            = "file_sync"
	rawOperationClose               = "close"
	rawOperationRename              = "rename"
	rawOperationParentDirectorySync = "parent_directory_sync"
)

type RawYAMLWorkflowRepository struct {
	hookMu sync.RWMutex
	hook   func(operation, path string) error
}

var _ ports.RawWorkflowRepository = (*RawYAMLWorkflowRepository)(nil)

func NewRawYAMLWorkflowRepository() *RawYAMLWorkflowRepository {
	return &RawYAMLWorkflowRepository{}
}

func (r *RawYAMLWorkflowRepository) setRawWorkflowOperationHook(hook func(operation, path string) error) {
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	r.hook = hook
}

func (r *RawYAMLWorkflowRepository) runOperationHook(operation, path string) error {
	r.hookMu.RLock()
	hook := r.hook
	r.hookMu.RUnlock()
	if hook == nil {
		return nil
	}
	return hook(operation, path)
}

func (r *RawYAMLWorkflowRepository) OpenRawWorkflow(ctx context.Context, path string) (schema.RawWorkflow, error) {
	if err := validateRawWorkflowPath(path); err != nil {
		return schema.RawWorkflow{}, err
	}
	if err := ctx.Err(); err != nil {
		return schema.RawWorkflow{}, fmt.Errorf("open workflow: %w", err)
	}

	source, err := r.readWorkflow(path)
	if err != nil {
		return schema.RawWorkflow{}, err
	}
	raw := schema.NewRawWorkflow(path, source, schema.NewRevision(source), nil, nil)

	document, parseErr := parseYAMLDocument(source)
	if parseErr != nil {
		return raw, domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputInvalidFormat,
			"parse workflow "+path,
			map[string]any{"path": path, "operation": "parse"},
			errors.New("invalid YAML document"),
		)
	}
	view := &yamlDocumentView{root: document}
	raw.View = view

	reference, referenceErr := referenceFromView(view)
	if referenceErr != nil {
		return raw, referenceErr
	}
	raw.Reference = reference
	return raw, nil
}

//nolint:gocritic // The frozen RawWorkflowRepository API passes the immutable snapshot by value.
func (r *RawYAMLWorkflowRepository) RenderMigration(
	ctx context.Context,
	raw schema.RawWorkflow,
	edits []schema.Edit,
) (schema.MigrationPreview, error) {
	if err := ctx.Err(); err != nil {
		return schema.MigrationPreview{}, fmt.Errorf("render workflow migration: %w", err)
	}
	if len(edits) == 0 {
		return schema.MigrationPreview{Revision: raw.Revision, Draft: slices.Clone(raw.Bytes)}, nil
	}

	draft := slices.Clone(raw.Bytes)
	for i := range edits {
		if err := ctx.Err(); err != nil {
			return schema.MigrationPreview{}, fmt.Errorf("render workflow migration: %w", err)
		}
		updated, err := applyRawWorkflowEdit(draft, &edits[i])
		if err != nil {
			return schema.MigrationPreview{}, err
		}
		draft = updated
	}

	if _, err := parseYAMLDocument(draft); err != nil {
		return schema.MigrationPreview{}, writeWorkflowError(raw.Path, "serialize", errors.New("rendered YAML is invalid"))
	}
	return schema.MigrationPreview{
		Revision: raw.Revision,
		Draft:    draft,
		Diff:     unifiedWorkflowDiff(raw.Bytes, draft),
	}, nil
}

func (r *RawYAMLWorkflowRepository) CompareAndSave(
	ctx context.Context,
	path string,
	expected schema.Revision,
	draft []byte,
) (schema.Revision, error) {
	if err := validateRawWorkflowPath(path); err != nil {
		return schema.Revision(""), err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return schema.Revision(""), fmt.Errorf("save workflow: %w", ctxErr)
	}

	current, err := r.readWorkflow(path)
	if err != nil {
		return schema.Revision(""), err
	}
	actual := schema.NewRevision(current)
	if actual != expected {
		return schema.Revision(""), staleWorkflowError(path, expected, actual)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return schema.Revision(""), fmt.Errorf("save workflow: %w", ctxErr)
	}

	info, err := os.Stat(path)
	if err != nil {
		return schema.Revision(""), readWorkflowError(path, err)
	}
	if err := r.commitWorkflow(ctx, path, expected, draft, info.Mode().Perm()); err != nil {
		return schema.Revision(""), err
	}
	return schema.NewRevision(draft), nil
}

func (r *RawYAMLWorkflowRepository) readWorkflow(path string) ([]byte, error) {
	if err := r.runOperationHook(rawOperationRead, path); err != nil {
		return nil, readWorkflowError(path, err)
	}
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, readWorkflowError(path, err)
	}
	return source, nil
}

func (r *RawYAMLWorkflowRepository) commitWorkflow(
	ctx context.Context,
	path string,
	expected schema.Revision,
	draft []byte,
	mode os.FileMode,
) error {
	directory := filepath.Dir(path)
	tempHint := filepath.Join(directory, "."+filepath.Base(path)+".tmp")
	if err := r.runOperationHook(rawOperationCreate, tempHint); err != nil {
		return writeWorkflowError(path, rawOperationCreate, err)
	}
	temp, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return writeWorkflowError(path, rawOperationCreate, err)
	}
	tempPath := temp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = temp.Close()
		}
		_ = os.Remove(tempPath)
	}()

	if err = temp.Chmod(mode); err != nil {
		return writeWorkflowError(path, "chmod", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("save workflow: %w", ctxErr)
	}
	if err = r.runOperationHook(rawOperationWrite, tempPath); err == nil {
		var written int
		written, err = temp.Write(draft)
		if err == nil && written != len(draft) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		return writeWorkflowError(path, rawOperationWrite, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("save workflow: %w", ctxErr)
	}
	if err = r.runOperationHook(rawOperationFileSync, tempPath); err == nil {
		err = temp.Sync()
	}
	if err != nil {
		return writeWorkflowError(path, rawOperationFileSync, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("save workflow: %w", ctxErr)
	}
	if err = r.runOperationHook(rawOperationClose, tempPath); err != nil {
		_ = temp.Close()
		closed = true
		return writeWorkflowError(path, rawOperationClose, err)
	}
	if err = temp.Close(); err != nil {
		closed = true
		return writeWorkflowError(path, rawOperationClose, err)
	}
	closed = true
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("save workflow: %w", ctxErr)
	}
	lock, err := acquireRawWorkflowDirectoryLock(ctx, directory)
	if err != nil {
		return writeWorkflowError(path, "lock", err)
	}
	defer func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:gosec // File descriptors fit int on supported platforms.
		_ = lock.Close()
	}()
	current, err := r.readWorkflow(path)
	if err != nil {
		return err
	}
	actual := schema.NewRevision(current)
	if actual != expected {
		return staleWorkflowError(path, expected, actual)
	}
	if err = r.runOperationHook(rawOperationRename, tempPath); err == nil {
		err = os.Rename(tempPath, path)
	}
	if err != nil {
		return writeWorkflowError(path, rawOperationRename, err)
	}

	if err = r.syncParentDirectory(directory); err != nil {
		return writeWorkflowError(path, rawOperationParentDirectorySync, err)
	}
	return nil
}

// acquireRawWorkflowDirectoryLock serializes the final compare-and-replace
// transaction across processes without leaving a lock file beside the workflow.
func acquireRawWorkflowDirectoryLock(ctx context.Context, directory string) (*os.File, error) {
	lock, err := os.Open(directory)
	if err != nil {
		return nil, err
	}
	retry := time.NewTicker(rawWorkflowLockPollInterval)
	defer retry.Stop()
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = lock.Close()
			return nil, fmt.Errorf("wait for raw workflow lock: %w", ctxErr)
		}
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // File descriptors fit int on supported platforms.
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = lock.Close()
			return nil, fmt.Errorf("acquire raw workflow lock: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, fmt.Errorf("wait for raw workflow lock: %w", ctx.Err())
		case <-retry.C:
		}
	}
}

func (r *RawYAMLWorkflowRepository) syncParentDirectory(directory string) error {
	if err := r.runOperationHook(rawOperationParentDirectorySync, directory); err != nil {
		return err
	}
	parent, err := os.Open(directory)
	if err != nil {
		return err
	}
	if err = parent.Sync(); err != nil {
		_ = parent.Close()
		return err
	}
	return parent.Close()
}

func validateRawWorkflowPath(path string) error {
	cleaned := filepath.Clean(path)
	invalid := path == "" || path == "." || cleaned != path
	for _, component := range strings.Split(path, string(filepath.Separator)) {
		invalid = invalid || component == ".."
	}
	if !invalid {
		return nil
	}
	return domainerrors.NewUserError(
		domainerrors.ErrorCodeUserInputInvalidFormat,
		"invalid workflow path "+path,
		map[string]any{"path": path},
		nil,
	)
}

func readWorkflowError(path string, cause error) error {
	code := domainerrors.ErrorCodeSystemIOReadFailed
	if errors.Is(cause, os.ErrPermission) {
		code = domainerrors.ErrorCodeSystemIOPermissionDenied
	}
	return domainerrors.NewSystemError(
		code,
		"read workflow "+path,
		map[string]any{"path": path, "operation": rawOperationRead},
		cause,
	)
}

func writeWorkflowError(path, operation string, cause error) error {
	code := domainerrors.ErrorCodeSystemIOWriteFailed
	if errors.Is(cause, os.ErrPermission) {
		code = domainerrors.ErrorCodeSystemIOPermissionDenied
	}
	return domainerrors.NewSystemError(
		code,
		"write workflow "+path,
		map[string]any{"path": path, "operation": operation},
		cause,
	)
}

func staleWorkflowError(path string, expected, actual schema.Revision) error {
	stale := &schema.StaleRevisionError{Expected: expected, Actual: actual}
	return domainerrors.NewUserError(
		domainerrors.ErrorCodeUserSchemaStaleRevision,
		stale.Error(),
		map[string]any{"path": path, "expected_revision": expected, "actual_revision": actual},
		stale,
	)
}

type yamlDocumentView struct {
	root *yaml.Node
}

func (v *yamlDocumentView) Lookup(path string) (any, bool) {
	node, ok := lookupYAMLPath(v.root, splitYAMLPath(path))
	if !ok {
		return nil, false
	}
	value, err := yamlNodeValue(node)
	if err != nil {
		return nil, false
	}
	return value, true
}

func (v *yamlDocumentView) Has(path string) bool {
	_, ok := lookupYAMLPath(v.root, splitYAMLPath(path))
	return ok
}

func parseYAMLDocument(source []byte) (*yaml.Node, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(source, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 {
		return nil, errors.New("YAML document has no root node")
	}
	return document.Content[0], nil
}

func referenceFromView(view schema.DocumentView) (*schema.Reference, error) {
	idValue, hasID := view.Lookup("schema.id")
	versionValue, hasVersion := view.Lookup("schema.version")
	if !hasID && !hasVersion && !view.Has("schema") {
		var reference *schema.Reference
		return reference, nil
	}
	id, idOK := idValue.(string)
	version, versionOK := versionValue.(string)
	if !hasID {
		idOK = true
	}
	if !hasVersion {
		versionOK = true
	}
	if !idOK || !versionOK {
		return nil, &schema.InvalidReferenceError{
			ID: id, Version: version, Reason: "schema ID and version must be strings",
		}
	}
	return mapSchemaReference(&yamlSchemaReference{ID: id, Version: version})
}

func splitYAMLPath(path string) []string {
	if path == "" {
		return nil
	}
	return strings.Split(path, ".")
}

func lookupYAMLPath(root *yaml.Node, parts []string) (*yaml.Node, bool) {
	current := root
	for _, part := range parts {
		if current.Kind == yaml.AliasNode {
			current = current.Alias
		}
		if current == nil || current.Kind != yaml.MappingNode {
			return nil, false
		}
		var found *yaml.Node
		for i := 0; i+1 < len(current.Content); i += 2 {
			if current.Content[i].Value == part {
				if found != nil {
					return nil, false
				}
				found = current.Content[i+1]
			}
		}
		if found == nil {
			return nil, false
		}
		current = found
	}
	return current, true
}

func yamlNodeValue(node *yaml.Node) (any, error) {
	if node == nil {
		return nil, errors.New("nil YAML node")
	}
	if node.Kind == yaml.AliasNode {
		return yamlNodeValue(node.Alias)
	}
	switch node.Kind {
	case yaml.MappingNode:
		result := make(map[string]any, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			value, err := yamlNodeValue(node.Content[i+1])
			if err != nil {
				return nil, err
			}
			result[key] = value
		}
		return result, nil
	case yaml.SequenceNode:
		result := make([]any, len(node.Content))
		for i := range node.Content {
			value, err := yamlNodeValue(node.Content[i])
			if err != nil {
				return nil, err
			}
			result[i] = value
		}
		return result, nil
	case yaml.ScalarNode:
		var result any
		if err := node.Decode(&result); err != nil {
			return nil, err
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", node.Kind)
	}
}

type yamlPatch struct {
	start       int
	end         int
	replacement []byte
}

func applyRawWorkflowEdit(source []byte, edit *schema.Edit) ([]byte, error) {
	root, err := parseYAMLDocument(source)
	if err != nil {
		return nil, writeWorkflowError("", "serialize", errors.New("invalid YAML document"))
	}
	parts := splitYAMLPath(edit.Path)
	if len(parts) == 0 {
		return nil, manualResolution(edit.Path)
	}

	var patch yamlPatch
	switch edit.Operation {
	case schema.EditRename:
		patch, err = renameYAMLPatch(source, root, parts, edit.Value)
	case schema.EditSet:
		patch, err = setYAMLPatch(source, root, parts, edit.Value)
	case schema.EditRemove:
		patch, err = removeYAMLPatch(source, root, parts)
	default:
		err = manualResolution(edit.Path)
	}
	if err != nil {
		return nil, err
	}
	if patch.start < 0 || patch.end < patch.start || patch.end > len(source) {
		return nil, manualResolution(edit.Path)
	}

	updated := slices.Concat(source[:patch.start], patch.replacement, source[patch.end:])
	if err := verifyRawWorkflowEdit(updated, edit); err != nil {
		return nil, err
	}
	return updated, nil
}

func renameYAMLPatch(source []byte, root *yaml.Node, parts []string, value any) (yamlPatch, error) {
	target, ok := value.(string)
	if !ok {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	targetParts := splitYAMLPath(target)
	if len(targetParts) != len(parts) || !slices.Equal(targetParts[:len(parts)-1], parts[:len(parts)-1]) {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	parent, key, _, ok := locateYAMLPair(root, parts)
	if !ok {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	if _, _, _, exists := locateYAMLPair(root, targetParts); exists {
		return yamlPatch{}, manualResolution(target)
	}
	layout := newYAMLSourceLayout(source)
	start, err := layout.offset(key.Line, key.Column)
	if err != nil {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	end, err := yamlKeyTokenEnd(source, start, parent.Style&yaml.FlowStyle != 0)
	if err != nil {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	replacement, err := encodeYAMLKey(targetParts[len(targetParts)-1], key.Style)
	if err != nil {
		return yamlPatch{}, writeWorkflowError("", "serialize", errors.New("YAML key cannot be serialized"))
	}
	return yamlPatch{start: start, end: end, replacement: replacement}, nil
}

func setYAMLPatch(source []byte, root *yaml.Node, parts []string, value any) (yamlPatch, error) {
	serialized, err := marshalYAMLValue(value)
	if err != nil {
		return yamlPatch{}, writeWorkflowError("", "serialize", errors.New("YAML value cannot be serialized"))
	}
	parentParts := parts[:len(parts)-1]
	parent, ok := lookupYAMLPath(root, parentParts)
	if !ok || parent.Kind != yaml.MappingNode {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	_, _, existing, exists := locateYAMLPair(root, parts)
	if exists {
		if yamlSubtreeHasAnchor(existing) {
			return yamlPatch{}, manualResolution(strings.Join(parts, "."))
		}
		return replaceYAMLValuePatch(source, parent, existing, serialized, strings.Join(parts, "."))
	}
	return insertYAMLPairPatch(source, parent, parts[len(parts)-1], serialized, strings.Join(parts, "."))
}

func removeYAMLPatch(source []byte, root *yaml.Node, parts []string) (yamlPatch, error) {
	parent, key, value, ok := locateYAMLPair(root, parts)
	if !ok || yamlSubtreeHasAnchor(value) {
		return yamlPatch{}, manualResolution(strings.Join(parts, "."))
	}
	return removeYAMLPairPatch(source, parent, key, strings.Join(parts, "."))
}

func locateYAMLPair(root *yaml.Node, parts []string) (parent, key, value *yaml.Node, found bool) {
	if len(parts) == 0 {
		return nil, nil, nil, false
	}
	parent, ok := lookupYAMLPath(root, parts[:len(parts)-1])
	if !ok || parent.Kind != yaml.MappingNode {
		return nil, nil, nil, false
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value != parts[len(parts)-1] {
			continue
		}
		if key != nil {
			return nil, nil, nil, false
		}
		key, value = parent.Content[i], parent.Content[i+1]
	}
	return parent, key, value, key != nil
}

func yamlSubtreeHasAnchor(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Anchor != "" || node.Kind == yaml.AliasNode {
		return true
	}
	for i := range node.Content {
		if yamlSubtreeHasAnchor(node.Content[i]) {
			return true
		}
	}
	return false
}

func verifyRawWorkflowEdit(source []byte, edit *schema.Edit) error {
	root, err := parseYAMLDocument(source)
	if err != nil {
		return writeWorkflowError("", "serialize", errors.New("rendered YAML is invalid"))
	}
	switch edit.Operation {
	case schema.EditRename:
		target, ok := edit.Value.(string)
		if !ok {
			return manualResolution(edit.Path)
		}
		_, oldExists := lookupYAMLPath(root, splitYAMLPath(edit.Path))
		_, newExists := lookupYAMLPath(root, splitYAMLPath(target))
		if oldExists || !newExists {
			return manualResolution(edit.Path)
		}
	case schema.EditSet:
		node, ok := lookupYAMLPath(root, splitYAMLPath(edit.Path))
		if !ok {
			return manualResolution(edit.Path)
		}
		actual, valueErr := yamlNodeValue(node)
		if valueErr != nil || !reflect.DeepEqual(normalizeYAMLValue(edit.Value), actual) {
			return manualResolution(edit.Path)
		}
	case schema.EditRemove:
		if _, ok := lookupYAMLPath(root, splitYAMLPath(edit.Path)); ok {
			return manualResolution(edit.Path)
		}
	}
	return nil
}

func normalizeYAMLValue(value any) any {
	encoded, err := yaml.Marshal(value)
	if err != nil {
		return value
	}
	var normalized any
	if err = yaml.Unmarshal(encoded, &normalized); err != nil {
		return value
	}
	return normalized
}

func manualResolution(path string) error {
	return &schema.ManualResolutionError{Diagnostic: schema.Diagnostic{
		Path:         path,
		Severity:     schema.SeverityError,
		Code:         schema.DiagnosticCode("schema_manual_resolution_required"),
		Message:      "migration edit cannot be applied safely",
		ManualAction: "edit the workflow manually",
	}}
}

type yamlSourceLayout struct {
	source     []byte
	lineStarts []int
}

func newYAMLSourceLayout(source []byte) yamlSourceLayout {
	starts := []int{0}
	for i, value := range source {
		if value == '\n' {
			starts = append(starts, i+1)
		}
	}
	return yamlSourceLayout{source: source, lineStarts: starts}
}

func (l yamlSourceLayout) offset(line, column int) (int, error) {
	if line < 1 || line > len(l.lineStarts) || column < 1 {
		return 0, errors.New("YAML position is outside source")
	}
	start := l.lineStarts[line-1]
	end := len(l.source)
	if line < len(l.lineStarts) {
		end = l.lineStarts[line]
	}
	offset := start
	for currentColumn := 1; currentColumn < column; currentColumn++ {
		if offset >= end {
			return 0, errors.New("YAML column is outside source")
		}
		_, width := utf8.DecodeRune(l.source[offset:end])
		if width == 0 {
			return 0, errors.New("invalid UTF-8 position")
		}
		offset += width
	}
	return offset, nil
}

func yamlKeyTokenEnd(source []byte, start int, flow bool) (int, error) {
	if start >= len(source) {
		return 0, errors.New("missing YAML key")
	}
	if source[start] == '\'' || source[start] == '"' {
		return quotedYAMLTokenEnd(source, start)
	}
	for i := start; i < len(source); i++ {
		if source[i] == ':' {
			return i, nil
		}
		if source[i] == '\n' || source[i] == '\r' || (flow && source[i] == '}') {
			break
		}
	}
	return 0, errors.New("YAML key delimiter not found")
}

func quotedYAMLTokenEnd(source []byte, start int) (int, error) {
	quote := source[start]
	for i := start + 1; i < len(source); i++ {
		if quote == '"' && source[i] == '\\' {
			i++
			continue
		}
		if source[i] != quote {
			continue
		}
		if quote == '\'' && i+1 < len(source) && source[i+1] == '\'' {
			i++
			continue
		}
		return i + 1, nil
	}
	return 0, errors.New("unterminated quoted YAML token")
}

func encodeYAMLKey(value string, style yaml.Style) ([]byte, error) {
	switch {
	case style&yaml.SingleQuotedStyle != 0:
		return []byte("'" + strings.ReplaceAll(value, "'", "''") + "'"), nil
	case style&yaml.DoubleQuotedStyle != 0:
		node := yaml.Node{Kind: yaml.ScalarNode, Value: value, Style: yaml.DoubleQuotedStyle}
		encoded, err := yaml.Marshal(&node)
		return bytes.TrimSuffix(encoded, []byte("\n")), err
	default:
		return marshalYAMLValue(value)
	}
}

func marshalYAMLValue(value any) (encoded []byte, err error) {
	defer func() {
		if recover() != nil {
			encoded = nil
			err = errors.New("unsupported YAML value")
		}
	}()
	encoded, err = yaml.Marshal(value)
	if err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(encoded, []byte("\n")), nil
}

func replaceYAMLValuePatch(
	source []byte,
	parent, value *yaml.Node,
	serialized []byte,
	path string,
) (yamlPatch, error) {
	layout := newYAMLSourceLayout(source)
	start, err := layout.offset(value.Line, value.Column)
	if err != nil {
		return yamlPatch{}, manualResolution(path)
	}
	if value.Kind != yaml.ScalarNode && value.Style&yaml.FlowStyle == 0 {
		return yamlPatch{}, manualResolution(path)
	}
	end, err := yamlValueTokenEnd(source, start, parent.Style&yaml.FlowStyle != 0)
	if err != nil {
		return yamlPatch{}, manualResolution(path)
	}
	return yamlPatch{start: start, end: end, replacement: serialized}, nil
}

func yamlValueTokenEnd(source []byte, start int, flow bool) (int, error) {
	if start >= len(source) {
		return 0, errors.New("missing YAML value")
	}
	if source[start] == '\'' || source[start] == '"' {
		return quotedYAMLTokenEnd(source, start)
	}
	if source[start] == '[' || source[start] == '{' {
		return balancedYAMLTokenEnd(source, start)
	}
	end := start
	for end < len(source) {
		value := source[end]
		if value == '\n' || value == '\r' || (flow && (value == ',' || value == ']' || value == '}')) {
			break
		}
		if value == '#' && (end == start || source[end-1] == ' ' || source[end-1] == '\t') {
			break
		}
		end++
	}
	for end > start && (source[end-1] == ' ' || source[end-1] == '\t') {
		end--
	}
	if end == start {
		return 0, errors.New("empty YAML value")
	}
	return end, nil
}

func balancedYAMLTokenEnd(source []byte, start int) (int, error) {
	stack := []byte{source[start]}
	var quote byte
	for i := start + 1; i < len(source); i++ {
		value := source[i]
		if quote != 0 {
			if quote == '"' && value == '\\' {
				i++
				continue
			}
			if value == quote {
				quote = 0
			}
			continue
		}
		if value == '\'' || value == '"' {
			quote = value
			continue
		}
		switch value {
		case '[', '{':
			stack = append(stack, value)
		case ']', '}':
			if len(stack) == 0 {
				return 0, errors.New("unbalanced YAML flow collection")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i + 1, nil
			}
		}
	}
	return 0, errors.New("unterminated YAML flow collection")
}

func insertYAMLPairPatch(source []byte, parent *yaml.Node, key string, value []byte, path string) (yamlPatch, error) {
	encodedKey, err := encodeYAMLKey(key, 0)
	if err != nil {
		return yamlPatch{}, writeWorkflowError("", "serialize", errors.New("YAML key cannot be serialized"))
	}
	if parent.Style&yaml.FlowStyle != 0 {
		layout := newYAMLSourceLayout(source)
		start, positionErr := layout.offset(parent.Line, parent.Column)
		if positionErr != nil {
			return yamlPatch{}, manualResolution(path)
		}
		end, positionErr := balancedYAMLTokenEnd(source, start)
		if positionErr != nil {
			return yamlPatch{}, manualResolution(path)
		}
		prefix := []byte(nil)
		if len(parent.Content) > 0 {
			prefix = []byte(", ")
		}
		replacement := slices.Concat(prefix, encodedKey, []byte(": "), value)
		return yamlPatch{start: end - 1, end: end - 1, replacement: replacement}, nil
	}
	if len(parent.Content) == 0 {
		return yamlPatch{}, manualResolution(path)
	}

	lastKey := parent.Content[len(parent.Content)-2]
	insertAt := blockYAMLPairEnd(source, parent, lastKey)
	lineEnding := yamlLineEnding(source)
	indent := bytes.Repeat([]byte(" "), max(lastKey.Column-1, 0))
	var replacement []byte
	if bytes.Contains(value, []byte("\n")) {
		replacement = slices.Concat(
			indent, encodedKey, []byte(":"), lineEnding, indent, []byte("  "),
			indentYAMLValue(value, indent, lineEnding), lineEnding,
		)
	} else {
		replacement = slices.Concat(indent, encodedKey, []byte(": "), value, lineEnding)
	}
	if insertAt > 0 && source[insertAt-1] != '\n' {
		replacement = slices.Concat(lineEnding, replacement)
	}
	return yamlPatch{start: insertAt, end: insertAt, replacement: replacement}, nil
}

func indentYAMLValue(value, indent, lineEnding []byte) []byte {
	lines := bytes.Split(value, []byte("\n"))
	if len(lines) == 1 {
		return value
	}
	continuation := slices.Concat(lineEnding, indent, []byte("  "))
	return bytes.Join(lines, continuation)
}

func removeYAMLPairPatch(source []byte, parent, key *yaml.Node, path string) (yamlPatch, error) {
	layout := newYAMLSourceLayout(source)
	keyStart, err := layout.offset(key.Line, key.Column)
	if err != nil {
		return yamlPatch{}, manualResolution(path)
	}
	if parent.Style&yaml.FlowStyle != 0 {
		return removeFlowYAMLPairPatch(source, parent, key, keyStart, path)
	}
	lineStart := layout.lineStarts[key.Line-1]
	return yamlPatch{start: lineStart, end: blockYAMLPairEnd(source, parent, key)}, nil
}

func blockYAMLPairEnd(source []byte, parent, key *yaml.Node) int {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i] != key || i+2 >= len(parent.Content) {
			continue
		}
		layout := newYAMLSourceLayout(source)
		return layout.lineStarts[parent.Content[i+2].Line-1]
	}
	layout := newYAMLSourceLayout(source)
	keyIndent := key.Column - 1
	for line := key.Line; line < len(layout.lineStarts); line++ {
		start := layout.lineStarts[line]
		end := len(source)
		if line+1 < len(layout.lineStarts) {
			end = layout.lineStarts[line+1]
		}
		content := bytes.TrimRight(source[start:end], "\r\n")
		trimmed := bytes.TrimLeft(content, " ")
		if len(trimmed) == 0 {
			continue
		}
		indent := len(content) - len(trimmed)
		if indent < keyIndent {
			return start
		}
	}
	return len(source)
}

func removeFlowYAMLPairPatch(
	source []byte,
	parent, key *yaml.Node,
	keyStart int,
	path string,
) (yamlPatch, error) {
	index := -1
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i] == key {
			index = i
			break
		}
	}
	if index < 0 {
		return yamlPatch{}, manualResolution(path)
	}
	if index+2 < len(parent.Content) {
		layout := newYAMLSourceLayout(source)
		next, err := layout.offset(parent.Content[index+2].Line, parent.Content[index+2].Column)
		if err != nil {
			return yamlPatch{}, manualResolution(path)
		}
		return yamlPatch{start: keyStart, end: next}, nil
	}
	if index > 0 {
		layout := newYAMLSourceLayout(source)
		previousValue := parent.Content[index-1]
		previousStart, err := layout.offset(previousValue.Line, previousValue.Column)
		if err != nil {
			return yamlPatch{}, manualResolution(path)
		}
		previousEnd, err := yamlValueTokenEnd(source, previousStart, true)
		if err != nil {
			return yamlPatch{}, manualResolution(path)
		}
		return yamlPatch{start: previousEnd, end: flowPairEnd(source, keyStart)}, nil
	}
	return yamlPatch{start: keyStart, end: flowPairEnd(source, keyStart)}, nil
}

func flowPairEnd(source []byte, keyStart int) int {
	depth := 0
	var quote byte
	for i := keyStart; i < len(source); i++ {
		value := source[i]
		if quote != 0 {
			if quote == '"' && value == '\\' {
				i++
				continue
			}
			if value == quote {
				quote = 0
			}
			continue
		}
		if value == '\'' || value == '"' {
			quote = value
			continue
		}
		switch value {
		case '[', '{':
			depth++
		case ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(source)
}

func yamlLineEnding(source []byte) []byte {
	if bytes.Contains(source, []byte("\r\n")) {
		return []byte("\r\n")
	}
	return []byte("\n")
}

func unifiedWorkflowDiff(original, draft []byte) string {
	if bytes.Equal(original, draft) {
		var diff string
		return diff
	}
	originalLines := splitDiffLines(original)
	draftLines := splitDiffLines(draft)
	var builder strings.Builder
	builder.WriteString("--- source\n+++ draft\n")
	fmt.Fprintf(&builder, "@@ -1,%d +1,%d @@\n", len(originalLines), len(draftLines))
	for _, line := range originalLines {
		builder.WriteByte('-')
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	for _, line := range draftLines {
		builder.WriteByte('+')
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	return builder.String()
}

func splitDiffLines(source []byte) []string {
	trimmed := bytes.TrimSuffix(source, []byte("\n"))
	if len(trimmed) == 0 {
		return nil
	}
	lines := strings.Split(string(trimmed), "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}
