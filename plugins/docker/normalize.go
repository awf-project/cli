package main

import (
	"encoding/json"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
)

var composeServicePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func normalizeDockerConfig(values map[string]any) (DockerConfig, error) {
	config := DockerConfig{DefaultTimeout: TimeoutOption{Set: true, Duration: 300 * time.Second}}
	var err error
	if value, ok := values["docker_host"]; ok {
		config.DockerHost, err = optionalString(value, "docker_host")
		if err != nil || !validDockerHost(config.DockerHost) {
			return DockerConfig{}, invalidInputError("docker_host", "must be a supported Docker endpoint")
		}
	}
	if value, ok := values["default_registry"]; ok {
		config.DefaultRegistry, err = optionalString(value, "default_registry")
		if err != nil || strings.ContainsAny(config.DefaultRegistry, "\x00@") {
			return DockerConfig{}, invalidInputError("default_registry", "must be a valid registry host")
		}
	}
	if value, ok := values["allowed_bind_roots"]; ok {
		encoded, ok := value.(string)
		var roots []string
		if !ok || json.Unmarshal([]byte(encoded), &roots) != nil || roots == nil {
			return DockerConfig{}, invalidInputError("allowed_bind_roots", "must be a JSON array of absolute paths")
		}
		for _, root := range roots {
			canonical, pathErr := canonicalExisting(root)
			if pathErr != nil || !filepath.IsAbs(root) {
				return DockerConfig{}, invalidInputError("allowed_bind_roots", "must contain existing absolute paths")
			}
			config.AllowedBindRoots = append(config.AllowedBindRoots, canonical)
		}
	}
	timeoutKey := "default_timeout"
	if _, exists := values["timeout"]; exists {
		timeoutKey = "timeout"
	}
	if value, ok := values[timeoutKey]; ok {
		config.DefaultTimeout, err = timeoutValue(value, timeoutKey)
		if err != nil {
			return DockerConfig{}, err
		}
	}
	return config, nil
}

func normalizeBuildRequest(values map[string]any, _ DockerConfig, pluginRoot string) (BuildRequest, error) {
	root, err := workflowRoot(values, pluginRoot)
	if err != nil {
		return BuildRequest{}, err
	}
	contextValue, err := requiredString(values, "context")
	if err != nil {
		return BuildRequest{}, err
	}
	tag, err := requiredString(values, "tag")
	if err != nil {
		return BuildRequest{}, err
	}
	contextPath, err := confinedPath(root, contextValue, "context")
	if err != nil {
		return BuildRequest{}, err
	}
	dockerfile := "Dockerfile"
	if raw, ok := values["dockerfile"]; ok {
		dockerfile, err = optionalString(raw, "dockerfile")
		if err != nil {
			return BuildRequest{}, err
		}
	}
	dockerfilePath, err := confinedPath(contextPath, dockerfile, "dockerfile")
	if err != nil {
		return BuildRequest{}, err
	}
	target, err := optionalStringFrom(values, "target")
	if err != nil {
		return BuildRequest{}, err
	}
	args, err := stringMapFrom(values, "build_args")
	if err != nil {
		return BuildRequest{}, err
	}
	return BuildRequest{Context: contextPath, Dockerfile: dockerfilePath, Tag: tag, Target: target, BuildArgs: args}, nil
}

func normalizePushRequest(values map[string]any, config DockerConfig) (PushRequest, error) {
	tag, err := requiredString(values, "tag")
	if err != nil {
		return PushRequest{}, err
	}
	if strings.Contains(tag, "@") || !hasImageTag(tag) {
		return PushRequest{}, invalidInputError("tag", "must be a tagged image reference without a digest")
	}
	named, err := reference.ParseNormalizedNamed(tag)
	if err != nil {
		return PushRequest{}, invalidInputError("tag", "must be a valid image reference")
	}
	registry, err := optionalStringFrom(values, "registry")
	if err != nil {
		return PushRequest{}, err
	}
	qualified := imageIsQualified(tag)
	if qualified && registry != "" {
		return PushRequest{}, invalidInputError("registry", "cannot be used with a qualified tag")
	}
	var registryHost string
	var hasNamespace bool
	if !qualified {
		if registry == "" {
			registry = config.DefaultRegistry
		}
		if registry == "" {
			registry = "docker.io"
		}
		registry = strings.TrimSuffix(registry, "/")
		registryHost, _, hasNamespace = strings.Cut(registry, "/")
		if !imageIsQualified(registryHost + "/image") {
			return PushRequest{}, invalidInputError("registry", "must be an explicit registry host or host:port")
		}
		named, err = reference.ParseNormalizedNamed(registry + "/" + tag)
		if err != nil {
			if hasNamespace {
				return PushRequest{}, invalidInputError("registry", "must resolve with the image tag to a valid repository")
			}
			return PushRequest{}, invalidInputError("tag", "must resolve to a valid image reference")
		}
	}
	host := reference.Domain(named)
	resolvedAlias := registryHost == "index.docker.io" && host == "docker.io"
	if !qualified && host != registryHost && !resolvedAlias {
		return PushRequest{}, invalidInputError("registry", "does not match the resolved image registry")
	}
	return PushRequest{Source: tag, Target: named.String(), RegistryHost: host}, nil
}

func normalizeRunRequest(values map[string]any, config DockerConfig, pluginRoot string) (RunRequest, error) {
	if err := validateRunOptions(values); err != nil {
		return RunRequest{}, err
	}
	root, err := workflowRoot(values, pluginRoot)
	if err != nil {
		return RunRequest{}, err
	}
	image, err := requiredString(values, "image")
	if err != nil {
		return RunRequest{}, err
	}
	command, err := normalizeRunCommand(values)
	if err != nil {
		return RunRequest{}, err
	}
	commandErr := validateRunCommand(command)
	if commandErr != nil {
		return RunRequest{}, commandErr
	}
	env, err := stringMapFrom(values, "env")
	if err != nil {
		return RunRequest{}, err
	}
	environmentErr := validateRunEnvironment(env)
	if environmentErr != nil {
		return RunRequest{}, environmentErr
	}
	bindStrings, err := stringSliceFrom(values, "volumes")
	if err != nil {
		return RunRequest{}, err
	}
	binds, err := normalizeBinds(bindStrings, root, config.AllowedBindRoots)
	if err != nil {
		return RunRequest{}, err
	}
	portStrings, err := stringSliceFrom(values, "ports")
	if err != nil {
		return RunRequest{}, err
	}
	ports, err := normalizePorts(portStrings)
	if err != nil {
		return RunRequest{}, err
	}
	timeout := TimeoutOption{}
	if value, ok := values["timeout"]; ok {
		timeout, err = timeoutValue(value, "timeout")
		if err != nil {
			return RunRequest{}, err
		}
	}
	return RunRequest{Image: image, Command: command, Env: env, Binds: binds, Ports: ports, Timeout: timeout}, nil
}

func validateRunOptions(values map[string]any) error {
	if _, ok := values["privileged"]; ok {
		return invalidInputError("privileged", "is not supported")
	}
	if network, ok := values["network"]; ok {
		if text, stringOK := network.(string); !stringOK || text == "host" {
			return invalidInputError("network", "host networking is not supported")
		}
		return invalidInputError("network", "is not supported")
	}
	return nil
}

func normalizeRunCommand(values map[string]any) ([]string, error) {
	command, hasCommand := values["command"]
	if _, hasArgv := values["argv"]; hasArgv {
		if hasCommand {
			return nil, invalidInputError("argv", "cannot be combined with command")
		}
		return stringSliceFrom(values, "argv")
	}
	if commandText, ok := command.(string); ok {
		return strings.Fields(commandText), nil
	}
	// The legacy custom step accepts an untyped config with an argv array.
	return stringSliceFrom(values, "command")
}

func validateRunCommand(command []string) error {
	for _, arg := range command {
		if strings.ContainsRune(arg, 0) {
			return invalidInputError("command", "must not contain NUL")
		}
	}
	return nil
}

func validateRunEnvironment(env map[string]string) error {
	for key := range env {
		if key == "" || strings.ContainsAny(key, "\x00=") {
			return invalidInputError("env", "contains an invalid key")
		}
	}
	return nil
}

func normalizeBinds(values []string, root string, allowedRoots []string) ([]BindMount, error) {
	binds := make([]BindMount, 0, len(values))
	for _, value := range values {
		bind, err := normalizeBind(value, root, allowedRoots)
		if err != nil {
			return nil, err
		}
		binds = append(binds, bind)
	}
	return binds, nil
}

func normalizePorts(values []string) ([]PortBinding, error) {
	ports := make([]PortBinding, 0, len(values))
	for _, value := range values {
		port, err := normalizePort(value)
		if err != nil {
			return nil, err
		}
		ports = append(ports, port)
	}
	return ports, nil
}

func normalizeStopRequest(values map[string]any) (StopRequest, error) {
	id, err := requiredString(values, "container_id")
	if err != nil {
		return StopRequest{}, err
	}
	request := StopRequest{ContainerID: id}
	if value, ok := values["timeout"]; ok {
		seconds, numberErr := nonnegativeInteger(value, "timeout")
		if numberErr != nil {
			return StopRequest{}, numberErr
		}
		request.GraceSeconds = &seconds
	}
	return request, nil
}

func normalizeComposeRequest(values map[string]any, config DockerConfig, pluginRoot string) (ComposeRequest, error) {
	root, err := workflowRoot(values, pluginRoot)
	if err != nil {
		return ComposeRequest{}, err
	}
	file := "compose.yaml"
	if value, ok := values["file"]; ok {
		file, err = optionalString(value, "file")
		if err != nil {
			return ComposeRequest{}, err
		}
	}
	file, err = confinedPath(root, file, "file")
	if err != nil {
		return ComposeRequest{}, err
	}
	services, err := stringSliceFrom(values, "services")
	if err != nil {
		return ComposeRequest{}, err
	}
	if len(services) == 0 {
		services = nil
	}
	for _, service := range services {
		if !composeServicePattern.MatchString(service) {
			return ComposeRequest{}, invalidInputError("services", "contains an invalid service name")
		}
	}
	detach, err := boolFrom(values, "detach")
	if err != nil {
		return ComposeRequest{}, err
	}
	volumes, err := boolFrom(values, "volumes")
	if err != nil {
		return ComposeRequest{}, err
	}
	return ComposeRequest{File: file, Services: services, Detach: detach, Volumes: volumes, BindRoots: append([]string{root}, config.AllowedBindRoots...)}, nil
}

func normalizeInspectRequest(values map[string]any) (InspectRequest, error) {
	target, err := requiredString(values, "target")
	if err != nil {
		return InspectRequest{}, err
	}
	return InspectRequest{Target: target}, nil
}

func mergeRunTimeout(request, plugin TimeoutOption) TimeoutOption {
	if request.Set {
		return request
	}
	return plugin
}

func requiredString(values map[string]any, field string) (string, error) {
	var empty string
	value, ok := values[field]
	if !ok {
		return empty, invalidInputError(field, "is required")
	}
	text, ok := value.(string)
	if !ok || text == "" {
		return empty, invalidInputError(field, "is required")
	}
	if strings.ContainsRune(text, 0) {
		return empty, invalidInputError(field, "must not contain NUL")
	}
	return text, nil
}

func optionalStringFrom(values map[string]any, field string) (string, error) {
	value, ok := values[field]
	if !ok {
		return string([]byte{}), nil
	}
	return optionalString(value, field)
}

func optionalString(value any, field string) (string, error) {
	var empty string
	text, ok := value.(string)
	if !ok {
		return empty, invalidInputError(field, "must be a string")
	}
	if strings.ContainsRune(text, 0) {
		return empty, invalidInputError(field, "must not contain NUL")
	}
	return text, nil
}

func stringSliceFrom(values map[string]any, field string) ([]string, error) {
	value, ok := values[field]
	if !ok {
		return []string(nil), nil
	}
	return stringSlice(value, field)
}

func stringSlice(value any, field string) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		if typed, typedOK := value.([]string); typedOK {
			result := make([]string, len(typed))
			copy(result, typed)
			return result, nil
		}
		return nil, invalidInputError(field, "must be an array of strings")
	}
	result := make([]string, len(items))
	for index, item := range items {
		text, stringOK := item.(string)
		if !stringOK {
			return nil, invalidInputError(field, "must be an array of strings")
		}
		result[index] = text
	}
	return result, nil
}

func stringMapFrom(values map[string]any, field string) (map[string]string, error) {
	value, ok := values[field]
	if !ok {
		return map[string]string(nil), nil
	}
	if typed, typedOK := value.(map[string]string); typedOK {
		result := make(map[string]string, len(typed))
		for key, item := range typed {
			result[key] = item
		}
		return result, nil
	}
	items, ok := value.(map[string]any)
	if !ok {
		return nil, invalidInputError(field, "must be an object of strings")
	}
	result := make(map[string]string, len(items))
	for key, item := range items {
		text, stringOK := item.(string)
		if !stringOK {
			return nil, invalidInputError(field, "must be an object of strings")
		}
		result[key] = text
	}
	return result, nil
}

func boolFrom(values map[string]any, field string) (bool, error) {
	value, ok := values[field]
	if !ok {
		return false, nil
	}
	result, valid := value.(bool)
	if !valid {
		return false, invalidInputError(field, "must be a boolean")
	}
	return result, nil
}

func nonnegativeInteger(value any, field string) (int, error) {
	var number int64
	switch typed := value.(type) {
	case int:
		number = int64(typed)
	case int64:
		number = typed
	case float64:
		if typed != math.Trunc(typed) || typed > math.MaxInt64 {
			return 0, invalidInputError(field, "must be an integer")
		}
		number = int64(typed)
	default:
		return 0, invalidInputError(field, "must be an integer")
	}
	if number < 0 {
		return 0, invalidInputError(field, "must be zero or greater")
	}
	if strconv.IntSize == 32 && number > math.MaxInt32 {
		return 0, invalidInputError(field, "must be an integer")
	}
	return int(number), nil
}

func timeoutValue(value any, field string) (TimeoutOption, error) {
	seconds, err := nonnegativeInteger(value, field)
	if err != nil {
		return TimeoutOption{}, err
	}
	if int64(seconds) > math.MaxInt64/int64(time.Second) {
		return TimeoutOption{}, invalidInputError(field, "exceeds the maximum supported duration")
	}
	return TimeoutOption{Set: true, Duration: time.Duration(seconds) * time.Second}, nil
}

func workflowRoot(values map[string]any, pluginRoot string) (string, error) {
	var empty string
	root, err := canonicalExisting(pluginRoot)
	if err != nil {
		return empty, invalidInputError("working_dir", "must be an existing directory")
	}
	if value, ok := values["working_dir"]; ok {
		working, stringErr := optionalString(value, "working_dir")
		if stringErr != nil {
			return empty, stringErr
		}
		if !filepath.IsAbs(working) {
			return empty, invalidInputError("working_dir", "must be an absolute path within the plugin root")
		}
		working, pathErr := canonicalExisting(working)
		if pathErr != nil || !pathWithin(root, working) {
			return empty, invalidInputError("working_dir", "must be an absolute path within the plugin root")
		}
		root = working
	}
	return root, nil
}

func confinedPath(root, value, field string) (string, error) {
	var empty string
	candidate := value
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	canonical, err := canonicalExisting(candidate)
	if err != nil || !pathWithin(root, canonical) {
		return empty, invalidInputError(field, "must resolve within the workflow root")
	}
	return canonical, nil
}

func canonicalExisting(path string) (string, error) {
	var empty string
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return empty, err
	}
	return filepath.EvalSymlinks(absolute)
}

func pathWithin(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func normalizeBind(value, workflowRoot string, allowedRoots []string) (BindMount, error) {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 || !filepath.IsAbs(parts[1]) {
		return BindMount{}, invalidInputError("volumes", "must contain source and absolute destination")
	}
	readOnly := false
	if len(parts) == 3 {
		if parts[2] != "ro" && parts[2] != "rw" {
			return BindMount{}, invalidInputError("volumes", "must use ro or rw mode")
		}
		readOnly = parts[2] == "ro"
	}
	candidate := parts[0]
	if !filepath.IsAbs(candidate) {
		if !strings.HasPrefix(candidate, "./") && !strings.HasPrefix(candidate, "../") {
			return BindMount{}, invalidInputError("volumes", "must contain source and absolute destination")
		}
		candidate = filepath.Join(workflowRoot, candidate)
	}
	source, err := canonicalExisting(candidate)
	if err != nil {
		return BindMount{}, invalidInputError("volumes", "source must exist within an allowed root")
	}
	allowed := pathWithin(workflowRoot, source)
	if filepath.IsAbs(parts[0]) {
		for _, root := range allowedRoots {
			allowed = allowed || pathWithin(root, source)
		}
	}
	if !allowed {
		return BindMount{}, invalidInputError("volumes", "source must exist within an allowed root")
	}
	return BindMount{Source: source, Destination: filepath.Clean(parts[1]), ReadOnly: readOnly}, nil
}

func normalizePort(value string) (PortBinding, error) {
	protocol := "tcp"
	address := value
	if strings.Contains(value, "/") {
		parts := strings.Split(value, "/")
		if len(parts) != 2 || (parts[1] != "tcp" && parts[1] != "udp") {
			return PortBinding{}, invalidInputError("ports", "must use host:container[/tcp|udp]")
		}
		address, protocol = parts[0], parts[1]
	}
	parts := strings.Split(address, ":")
	if len(parts) != 2 {
		return PortBinding{}, invalidInputError("ports", "must use host:container[/tcp|udp]")
	}
	host, hostErr := strconv.ParseUint(parts[0], 10, 16)
	container, containerErr := strconv.ParseUint(parts[1], 10, 16)
	if hostErr != nil || containerErr != nil || host == 0 || container == 0 {
		return PortBinding{}, invalidInputError("ports", "must use host:container[/tcp|udp]")
	}
	return PortBinding{HostPort: uint16(host), ContainerPort: uint16(container), Protocol: protocol}, nil
}

func validDockerHost(value string) bool {
	if value == "" {
		return true
	}
	parsed, err := url.Parse(value)
	return err == nil && !strings.ContainsRune(value, 0) && (parsed.Scheme == "unix" || parsed.Scheme == "tcp" || parsed.Scheme == "npipe")
}

func hasImageTag(value string) bool {
	slash := strings.LastIndex(value, "/")
	colon := strings.LastIndex(value, ":")
	return colon > slash && colon < len(value)-1
}

func imageIsQualified(value string) bool {
	first := strings.SplitN(value, "/", 2)
	return len(first) == 2 && (strings.Contains(first[0], ".") || strings.Contains(first[0], ":") || first[0] == "localhost")
}
