// Package skills loads optional, lower-trust Agent Skills for explicit host review.
// Loading never grants authority or changes an agent. A host may promote reviewed
// bodies to standing instructions with Activate or Apply BEFORE registering a new
// agent definition. There is no tool, model call, script runner or live mutation.
package skills

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var (
	ErrInvalid  = errors.New("skills: invalid input")
	ErrLimit    = errors.New("skills: limit exceeded")
	ErrNotFound = errors.New("skills: not found")
)

// Limits are byte budgets except for Skills, Entries, YAMLDepth and YAMLNodes.
// Zero fields select defaults; negatives and values above hard ceilings fail.
// TextBytes bounds BOTH Activate output and the COMPLETE Instructions in Apply.
// These are not token estimates; the engine's context/token budget still applies.
type Limits struct {
	Skills        int
	Entries       int
	FileBytes     int
	HeaderBytes   int
	BodyBytes     int
	MetadataBytes int
	TotalBytes    int
	TextBytes     int
	YAMLDepth     int
	YAMLNodes     int
}

func DefaultLimits() Limits {
	return Limits{Skills: 128, Entries: 512, FileBytes: 256 << 10, HeaderBytes: 16 << 10,
		BodyBytes: 128 << 10, MetadataBytes: 8 << 10, TotalBytes: 1 << 20,
		TextBytes: 256 << 10, YAMLDepth: 16, YAMLNodes: 2048}
}

// Option configures a load; registries cannot be reconfigured after loading.
type Option func(*Limits) error

// WithLimits replaces individual nonzero default fields. Each load takes at
// most one WithLimits option, avoiding order-sensitive budget configuration.
func WithLimits(l Limits) Option {
	return func(out *Limits) error {
		*out = l
		return nil
	}
}

func loadLimits(opts []Option) (Limits, error) {
	l := DefaultLimits()
	if len(opts) > 1 {
		return l, fmt.Errorf("%w: at most one limits option", ErrInvalid)
	}
	for _, o := range opts {
		if o == nil {
			return l, fmt.Errorf("%w: nil option", ErrInvalid)
		}
		if err := o(&l); err != nil {
			return l, err
		}
	}
	d := DefaultLimits()
	caps := Limits{Skills: 1024, Entries: 4096, FileBytes: 1 << 20, HeaderBytes: 64 << 10,
		BodyBytes: 1 << 20, MetadataBytes: 64 << 10, TotalBytes: 16 << 20,
		TextBytes: 4 << 20, YAMLDepth: 32, YAMLNodes: 8192}
	fields := []struct {
		name     string
		value    *int
		def, cap int
	}{
		{"Skills", &l.Skills, d.Skills, caps.Skills}, {"Entries", &l.Entries, d.Entries, caps.Entries},
		{"FileBytes", &l.FileBytes, d.FileBytes, caps.FileBytes}, {"HeaderBytes", &l.HeaderBytes, d.HeaderBytes, caps.HeaderBytes},
		{"BodyBytes", &l.BodyBytes, d.BodyBytes, caps.BodyBytes}, {"MetadataBytes", &l.MetadataBytes, d.MetadataBytes, caps.MetadataBytes},
		{"TotalBytes", &l.TotalBytes, d.TotalBytes, caps.TotalBytes}, {"TextBytes", &l.TextBytes, d.TextBytes, caps.TextBytes},
		{"YAMLDepth", &l.YAMLDepth, d.YAMLDepth, caps.YAMLDepth}, {"YAMLNodes", &l.YAMLNodes, d.YAMLNodes, caps.YAMLNodes},
	}
	for _, f := range fields {
		if *f.value < 0 || *f.value > f.cap {
			return l, fmt.Errorf("%w: %s must be 0..%d", ErrInvalid, f.name, f.cap)
		}
		if *f.value == 0 {
			*f.value = f.def
		}
	}
	return l, nil
}

// Source is raw SKILL.md content with its containing directory name. LoadRegistry
// is useful when a host already owns bounded bytes; content is never retained.
type Source struct {
	Name    string
	Content []byte
}

// Entry is the complete public catalog projection. No body, tool hints or
// arbitrary metadata is included, serialized, or logged by Catalog.
type Entry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Skill is a detached, UNTRUSTED review snapshot. AllowedTools is informational
// YAML metadata, not a ToolRef, allowlist, approval, capability or MCP unlock.
type Skill struct {
	Name          string
	Description   string
	License       string
	Compatibility string
	Metadata      map[string]string
	AllowedTools  string
	Body          string
}

// Registry owns immutable parsed values; all accessors return defensive copies.
// It is safe for concurrent Catalog, Inspect, Activate and Apply calls.
type Registry struct {
	skills  map[string]Skill
	catalog []Entry
	limits  Limits
}

func LoadRegistry(sources []Source, opts ...Option) (*Registry, error) {
	l, err := loadLimits(opts)
	if err != nil {
		return nil, err
	}
	return loadSources(sources, l)
}

func loadSources(sources []Source, l Limits) (*Registry, error) {
	if len(sources) > l.Skills {
		return nil, fmt.Errorf("%w: skill count > %d", ErrLimit, l.Skills)
	}
	r := &Registry{skills: make(map[string]Skill), limits: l, catalog: make([]Entry, 0, len(sources))}
	total := 0
	for _, source := range sources {
		if !validName(source.Name) {
			return nil, fmt.Errorf("%w: directory name %q", ErrInvalid, source.Name)
		}
		if _, ok := r.skills[source.Name]; ok {
			return nil, fmt.Errorf("%w: duplicate skill %q", ErrInvalid, source.Name)
		}
		if len(source.Content) > l.FileBytes {
			return nil, fmt.Errorf("%w: %s/SKILL.md file bytes > %d", ErrLimit, source.Name, l.FileBytes)
		}
		if len(source.Content) > l.TotalBytes-total {
			return nil, fmt.Errorf("%w: total loaded bytes > %d", ErrLimit, l.TotalBytes)
		}
		total += len(source.Content)
		skill, err := parse(source.Name, source.Content, l)
		if err != nil {
			return nil, fmt.Errorf("%s/SKILL.md: %w", source.Name, err)
		}
		r.skills[source.Name] = skill
		r.catalog = append(r.catalog, Entry{Name: skill.Name, Description: skill.Description})
	}
	sort.Slice(r.catalog, func(i, j int) bool { return r.catalog[i].Name < r.catalog[j].Name })
	return r, nil
}

func (r *Registry) Catalog() []Entry {
	if r == nil {
		return nil
	}
	return slices.Clone(r.catalog)
}

// Inspect is an explicit host-side review operation, NOT a model tool result.
func (r *Registry) Inspect(name string) (Skill, error) {
	if r == nil {
		return Skill{}, fmt.Errorf("%w: nil registry", ErrInvalid)
	}
	s, ok := r.skills[name]
	if !ok {
		return Skill{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if s.Metadata != nil {
		m := make(map[string]string, len(s.Metadata))
		for k, v := range s.Metadata {
			m[k] = v
		}
		s.Metadata = m
	}
	return s, nil
}

// Activate promotes ONLY the explicitly selected bodies to instructions, in the
// host's supplied order. Calling it means the host has reviewed and trusts them.
// It rejects duplicate names and all over-budget output, never truncating.
// Catalog descriptions and allowed-tools hints are deliberately not rendered.
func (r *Registry) Activate(names ...string) (string, error) {
	if r == nil || r.skills == nil {
		return "", fmt.Errorf("%w: uninitialized registry", ErrInvalid)
	}
	if len(names) > r.limits.Skills {
		return "", fmt.Errorf("%w: activation selections > %d", ErrLimit, r.limits.Skills)
	}
	seen := make(map[string]bool, len(names))
	var b strings.Builder
	for _, name := range names {
		if seen[name] {
			return "", fmt.Errorf("%w: duplicate activation %q", ErrInvalid, name)
		}
		seen[name] = true
		s, ok := r.skills[name]
		if !ok {
			return "", fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		prefix := "## Activated skill: " + name + "\n"
		separator := ""
		if b.Len() > 0 {
			separator = "\n\n"
		}
		if len(separator)+len(prefix)+len(s.Body) > r.limits.TextBytes-b.Len() {
			return "", fmt.Errorf("%w: activated text > %d bytes", ErrLimit, r.limits.TextBytes)
		}
		b.WriteString(separator)
		b.WriteString(prefix)
		b.WriteString(s.Body)
	}
	return b.String(), nil
}

// Apply returns a detached definition; it neither registers it nor changes any
// existing definition/run. Use a new version if changing a registered agent.
// The engine fingerprints Instructions normally; no new authority path exists.
func (r *Registry) Apply(def agent.AgentDefinition, names ...string) (agent.AgentDefinition, error) {
	text, err := r.Activate(names...)
	if err != nil {
		return agent.AgentDefinition{}, err
	}
	if len(def.Instructions) > r.limits.TextBytes {
		return agent.AgentDefinition{}, fmt.Errorf("%w: existing instructions > %d bytes", ErrLimit, r.limits.TextBytes)
	}
	sep := ""
	if def.Instructions != "" && text != "" {
		sep = "\n\n"
	}
	if len(sep)+len(text) > r.limits.TextBytes-len(def.Instructions) {
		return agent.AgentDefinition{}, fmt.Errorf("%w: complete instructions > %d bytes", ErrLimit, r.limits.TextBytes)
	}
	def.Instructions += sep + text
	def.Tools = slices.Clone(def.Tools)
	def.Acceptance = slices.Clone(def.Acceptance)
	def.Delegation.AllowedRoles = slices.Clone(def.Delegation.AllowedRoles)
	def.ResourceLimits = slices.Clone(def.ResourceLimits)
	return def, nil
}

func validName(name string) bool {
	if len(name) < 1 || len(name) > 64 || name[0] == '-' || name[len(name)-1] == '-' || strings.Contains(name, "--") {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}
