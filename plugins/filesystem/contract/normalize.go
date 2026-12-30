package contract

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// NormalizedRequest contains a single adapter target and its portable payload.
type NormalizedRequest struct {
	QualifiedOperation string
	Inputs             map[string]any
}

const invalidBackend = ""

func validBackend(name string) bool {
	return name == "local" || name == "s3" || name == "gcs" || name == "azure"
}

func validateDefaults(d Defaults) (Defaults, error) {
	if !validBackend(d.Backend) {
		return Defaults{}, errors.New("invalid filesystem backend")
	}
	if d.Root == "" {
		return d, nil
	}
	if !filepath.IsAbs(d.Root) || strings.ContainsRune(d.Root, 0) {
		return Defaults{}, errors.New("root must be an absolute path")
	}
	d.Root = filepath.Clean(d.Root)
	return d, nil
}

// Normalize validates a facade operation and routes copy by its destination.
func Normalize(operation string, inputs map[string]any, defaults Defaults) (NormalizedRequest, error) {
	verb, found := strings.CutPrefix(operation, "filesystem.")
	if !found {
		return NormalizedRequest{}, errors.New("expected filesystem operation")
	}
	c, err := lookup(verb)
	if err != nil {
		return NormalizedRequest{}, err
	}
	d, err := validateDefaults(defaults)
	if err != nil {
		return NormalizedRequest{}, err
	}
	out, err := project(c.Inputs, inputs)
	if err != nil {
		return NormalizedRequest{}, err
	}
	if len(out) != len(inputs) {
		return NormalizedRequest{}, errors.New("unexpected filesystem input")
	}
	if verb == "write" && (out["source"] == nil) == (out["content"] == nil) {
		return NormalizedRequest{}, errors.New("write requires exactly one of source or content")
	}
	for _, field := range []string{"source", "destination"} {
		path, ok := out[field].(string)
		if !ok {
			continue
		}
		out[field], err = localPath(path, d.Root)
		if err != nil {
			return NormalizedRequest{}, fmt.Errorf("%s: %w", field, err)
		}
	}
	backend, err := route(verb, out, d)
	if err != nil {
		return NormalizedRequest{}, err
	}
	delete(out, "backend")
	return NormalizedRequest{"filesystem-" + backend + "." + verb, out}, nil
}

func route(verb string, out map[string]any, d Defaults) (string, error) {
	if verb == "copy" {
		if _, err := resolveURI(out, "source_uri", d.Root, false); err != nil {
			return invalidBackend, err
		}
		return resolveURI(out, "destination_uri", d.Root, false)
	}
	if (out["uri"] == nil) == (out["path"] == nil) {
		return invalidBackend, errors.New("expected exactly one uri or path")
	}
	backend, explicit := out["backend"].(string)
	if explicit && !validBackend(backend) {
		return invalidBackend, errors.New("invalid backend override")
	}
	if out["uri"] != nil {
		resolved, err := resolveURI(out, "uri", d.Root, verb == "list")
		if err != nil {
			return invalidBackend, err
		}
		if explicit && backend != resolved {
			return invalidBackend, errors.New("backend conflicts with URI scheme")
		}
		return resolved, nil
	}
	if !explicit {
		backend = d.Backend
	}
	path, ok := out["path"].(string)
	if !ok {
		return invalidBackend, errors.New("expected path string")
	}
	if backend == "local" {
		resolved, err := localPath(path, d.Root)
		out["path"] = resolved
		return backend, err
	}
	container, key, _ := strings.Cut(path, "/")
	if strings.TrimSpace(container) == "" || strings.Contains(container, ":") || (key == "" && verb != "list") {
		return invalidBackend, errors.New("expected a cloud container and key")
	}
	return backend, nil
}

func resolveURI(out map[string]any, field, root string, list bool) (string, error) {
	raw, ok := out[field].(string)
	if !ok {
		return invalidBackend, fmt.Errorf("expected %s string", field)
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "?#") {
		return invalidBackend, fmt.Errorf("invalid %s", field)
	}
	var backend string
	switch u.Scheme {
	case "file":
		if u.Host != "" || !filepath.IsAbs(u.Path) {
			return invalidBackend, errors.New("expected absolute local file URI")
		}
		path, pathErr := localPath(u.Path, root)
		if pathErr != nil {
			return invalidBackend, pathErr
		}
		out[field] = (&url.URL{Scheme: "file", Path: path}).String()
		return "local", nil
	case "s3":
		backend = "s3"
	case "gs":
		backend = "gcs"
	case "azblob":
		backend = "azure"
	default:
		return invalidBackend, errors.New("unsupported filesystem URI scheme")
	}
	if strings.Contains(u.Host, ":") {
		return invalidBackend, errors.New("expected a cloud container without a port")
	}
	if u.Hostname() == "" || (!list && len(u.Path) <= 1) {
		return invalidBackend, errors.New("missing cloud authority or key")
	}
	return backend, nil
}

// This check is lexical. Adapters must enforce containment when opening files.
func localPath(path, root string) (string, error) {
	if strings.ContainsRune(path, 0) || hasParentComponent(path) {
		return path, errors.New("invalid local path")
	}
	if root == "" {
		if filepath.IsAbs(path) {
			return path, nil
		}
		return filepath.Clean(path), nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path, errors.New("local path outside root")
	}
	return path, nil
}

func hasParentComponent(path string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}
