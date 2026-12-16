package zerofs

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	corev1 "k8s.io/api/core/v1"
)

const (
	// ConfigOverlayPrefix marks StorageClass parameters that overlay zerofs.toml,
	// e.g. "zerofs.aws.disable_bulk_delete".
	ConfigOverlayPrefix = "zerofs."
	// EnvParamPrefix marks StorageClass parameters that become container env vars,
	// e.g. "env.RUST_LOG".
	EnvParamPrefix = "env."
)

var (
	tomlKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// configOverlay is a single zerofs.toml override addressed by its dotted path.
type configOverlay struct {
	path  []string
	value string
}

// parseOverrides extracts zerofs.* config overlays and env.* variables from
// StorageClass parameters. Both results are sorted so output is deterministic.
func parseOverrides(params map[string]string) ([]configOverlay, []corev1.EnvVar, error) {
	var overlays []configOverlay
	var env []corev1.EnvVar

	for key, value := range params {
		switch {
		case strings.HasPrefix(key, ConfigOverlayPrefix):
			path := strings.Split(strings.TrimPrefix(key, ConfigOverlayPrefix), ".")
			for _, part := range path {
				if !tomlKeyPattern.MatchString(part) {
					return nil, nil, fmt.Errorf("invalid parameter %q: %q is not a valid TOML key segment", key, part)
				}
			}
			overlays = append(overlays, configOverlay{path: path, value: value})
		case strings.HasPrefix(key, EnvParamPrefix):
			name := strings.TrimPrefix(key, EnvParamPrefix)
			if !envNamePattern.MatchString(name) {
				return nil, nil, fmt.Errorf("invalid parameter %q: %q is not a valid environment variable name", key, name)
			}
			env = append(env, corev1.EnvVar{Name: name, Value: value})
		}
	}

	sort.Slice(overlays, func(i, j int) bool {
		return strings.Join(overlays[i].path, ".") < strings.Join(overlays[j].path, ".")
	})
	sort.Slice(env, func(i, j int) bool { return env[i].Name < env[j].Name })
	return overlays, env, nil
}

// ValidateOverrides reports whether the zerofs.* and env.* parameters are well formed.
func ValidateOverrides(params map[string]string) error {
	_, _, err := parseOverrides(params)
	return err
}

// applyConfigOverlays merges overlays into a TOML document. Without overlays the
// document is returned untouched.
func applyConfigOverlays(config string, overlays []configOverlay) (string, error) {
	if len(overlays) == 0 {
		return config, nil
	}

	doc := map[string]any{}
	if err := toml.Unmarshal([]byte(config), &doc); err != nil {
		return "", fmt.Errorf("failed to parse generated config: %w", err)
	}

	for _, overlay := range overlays {
		if err := setPath(doc, overlay); err != nil {
			return "", err
		}
	}

	out, err := toml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("failed to render config: %w", err)
	}
	return string(out), nil
}

func setPath(doc map[string]any, overlay configOverlay) error {
	table := doc
	last := len(overlay.path) - 1
	for _, part := range overlay.path[:last] {
		switch next := table[part].(type) {
		case nil:
			child := map[string]any{}
			table[part] = child
			table = child
		case map[string]any:
			table = next
		default:
			return fmt.Errorf("cannot overlay %s: %q is not a table", strings.Join(overlay.path, "."), part)
		}
	}

	leaf := overlay.path[last]
	existing, exists := table[leaf]
	if _, isTable := existing.(map[string]any); isTable {
		return fmt.Errorf("cannot overlay %s: it is a table", strings.Join(overlay.path, "."))
	}
	// Keep the type of keys the base config already defines as strings
	// (e.g. aws.allow_http).
	if _, isString := existing.(string); exists && isString {
		table[leaf] = overlay.value
		return nil
	}
	table[leaf] = inferValue(overlay.value)
	return nil
}

// inferValue turns integers and floats into numbers; everything else, including
// "true" and "false", stays a string.
func inferValue(value string) any {
	if i, err := strconv.ParseInt(value, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(value, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
		return f
	}
	return value
}
