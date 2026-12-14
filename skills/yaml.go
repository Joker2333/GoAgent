package skills

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// splitFrontmatter recognizes delimiter LINES, not arbitrary substring matches.
// A later --- in the Markdown body is ordinary body text, never another header.
func splitFrontmatter(data []byte, l Limits) ([]byte, []byte, error) {
	if !utf8.Valid(data) {
		return nil, nil, fmt.Errorf("%w: SKILL.md is not UTF-8", ErrInvalid)
	}
	line := func(start int) (text []byte, next int) {
		i := bytes.IndexByte(data[start:], '\n')
		if i < 0 {
			return bytes.TrimSuffix(data[start:], []byte{'\r'}), len(data)
		}
		return bytes.TrimSuffix(data[start:start+i], []byte{'\r'}), start + i + 1
	}
	first, pos := line(0)
	if string(first) != "---" || pos == len(data) {
		return nil, nil, fmt.Errorf("%w: expected opening --- line", ErrInvalid)
	}
	headerStart := pos
	for pos < len(data) {
		start := pos
		t, next := line(pos)
		if string(t) == "---" {
			if start-headerStart > l.HeaderBytes {
				return nil, nil, fmt.Errorf("%w: frontmatter > %d bytes", ErrLimit, l.HeaderBytes)
			}
			body := data[next:]
			if len(body) > l.BodyBytes {
				return nil, nil, fmt.Errorf("%w: body > %d bytes", ErrLimit, l.BodyBytes)
			}
			return data[headerStart:start], body, nil
		}
		if next-headerStart > l.HeaderBytes {
			return nil, nil, fmt.Errorf("%w: frontmatter > %d bytes", ErrLimit, l.HeaderBytes)
		}
		pos = next
	}
	return nil, nil, fmt.Errorf("%w: missing closing --- line", ErrInvalid)
}

func parse(dir string, data []byte, l Limits) (Skill, error) {
	header, body, err := splitFrontmatter(data, l)
	if err != nil {
		return Skill{}, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(header))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return Skill{}, fmt.Errorf("%w: YAML: %v", ErrInvalid, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return Skill{}, fmt.Errorf("%w: exactly one YAML document required", ErrInvalid)
	}
	count := 0
	if err := validateNode(&doc, 0, &count, l); err != nil {
		return Skill{}, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || doc.Content[0].Tag != "!!map" {
		return Skill{}, fmt.Errorf("%w: frontmatter must be a mapping", ErrInvalid)
	}
	root := doc.Content[0]
	s := Skill{Body: string(body)}
	seen := map[string]bool{}
	for i := 0; i < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if err := requireString(k, "header key"); err != nil {
			return Skill{}, err
		}
		if seen[k.Value] {
			return Skill{}, fmt.Errorf("%w: duplicate header %q (line %d)", ErrInvalid, k.Value, k.Line)
		}
		seen[k.Value] = true
		if k.Value == "metadata" {
			m, err := parseMetadata(v, l)
			if err != nil {
				return Skill{}, err
			}
			s.Metadata = m
			continue
		}
		switch k.Value {
		case "name", "description", "license", "compatibility", "allowed-tools":
		default:
			return Skill{}, fmt.Errorf("%w: unknown header %q (line %d)", ErrInvalid, k.Value, k.Line)
		}
		if err := requireString(v, k.Value); err != nil {
			return Skill{}, err
		}
		switch k.Value {
		case "name":
			s.Name = v.Value
		case "description":
			s.Description = v.Value
		case "license":
			s.License = v.Value
		case "compatibility":
			s.Compatibility = v.Value
		case "allowed-tools":
			s.AllowedTools = v.Value
		}
	}
	if !validName(s.Name) || s.Name != dir {
		return Skill{}, fmt.Errorf("%w: name %q must be valid and match directory %q", ErrInvalid, s.Name, dir)
	}
	if strings.TrimSpace(s.Description) == "" || utf8.RuneCountInString(s.Description) > 1024 {
		return Skill{}, fmt.Errorf("%w: description must contain 1..1024 Unicode characters and non-whitespace", ErrInvalid)
	}
	if utf8.RuneCountInString(s.Compatibility) > 500 {
		return Skill{}, fmt.Errorf("%w: compatibility exceeds 500 Unicode characters", ErrInvalid)
	}
	return s, nil
}

func requireString(n *yaml.Node, field string) error {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return fmt.Errorf("%w: %s must be a YAML string (line %d)", ErrInvalid, field, n.Line)
	}
	return nil
}

func parseMetadata(n *yaml.Node, l Limits) (map[string]string, error) {
	if n.Kind != yaml.MappingNode || n.Tag != "!!map" {
		return nil, fmt.Errorf("%w: metadata must be a string map", ErrInvalid)
	}
	m := make(map[string]string, len(n.Content)/2)
	total := 0
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if err := requireString(k, "metadata key"); err != nil {
			return nil, err
		}
		if err := requireString(v, "metadata value"); err != nil {
			return nil, err
		}
		if _, ok := m[k.Value]; ok {
			return nil, fmt.Errorf("%w: duplicate metadata key %q", ErrInvalid, k.Value)
		}
		if len(k.Value)+len(v.Value) > l.MetadataBytes-total {
			return nil, fmt.Errorf("%w: decoded metadata > %d bytes", ErrLimit, l.MetadataBytes)
		}
		total += len(k.Value) + len(v.Value)
		m[k.Value] = v.Value
	}
	return m, nil
}

func validateNode(n *yaml.Node, depth int, count *int, l Limits) error {
	if depth > l.YAMLDepth {
		return fmt.Errorf("%w: YAML depth > %d", ErrLimit, l.YAMLDepth)
	}
	(*count)++
	if *count > l.YAMLNodes {
		return fmt.Errorf("%w: YAML nodes > %d", ErrLimit, l.YAMLNodes)
	}
	// No alias expansion or recursive graph traversal is ever performed. Reject
	// anchors too, making this restriction visible even for an unused anchor.
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return fmt.Errorf("%w: YAML aliases and anchors are unsupported", ErrInvalid)
	}
	switch n.Tag {
	case "", "!!map", "!!str", "!!seq", "!!null", "!!bool", "!!int", "!!float", "!!timestamp", "!!merge":
	default:
		return fmt.Errorf("%w: unsupported YAML tag %q", ErrInvalid, n.Tag)
	}
	if n.Kind == yaml.MappingNode && len(n.Content)%2 != 0 {
		return fmt.Errorf("%w: malformed YAML mapping", ErrInvalid)
	}
	for _, child := range n.Content {
		if err := validateNode(child, depth+1, count, l); err != nil {
			return err
		}
	}
	return nil
}
