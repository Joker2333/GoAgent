package anthropic

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type wireRequest struct {
	Model     string        `json:"model"`
	System    []wireBlock   `json:"system,omitempty"`
	Messages  []wireMessage `json:"messages"`
	Tools     []wireTool    `json:"tools,omitempty"`
	MaxTokens int           `json:"max_tokens"`
	Stream    bool          `json:"stream"`
}
type wireMessage struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}
type wireBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   *string         `json:"content,omitempty"`
}
type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func (m *Model) requestBody(req agent.ModelRequest) ([]byte, error) {
	model := req.Model
	if model == "" {
		model = m.model
	}
	if !identity(model) {
		return nil, invalidRequest("model is required and must be valid UTF-8 within the identity limit")
	}
	if req.MaxOutputTokens < 0 {
		return nil, invalidRequest("MaxOutputTokens cannot be negative")
	}
	maxTokens := req.MaxOutputTokens
	if maxTokens == 0 {
		maxTokens = 4096
	}
	w := wireRequest{Model: model, MaxTokens: maxTokens, Stream: true, Messages: make([]wireMessage, 0, len(req.Messages))}
	if !utf8.ValidString(req.Instructions) {
		return nil, invalidRequest("invalid instructions UTF-8")
	}
	if req.Instructions != "" {
		w.System = append(w.System, wireBlock{Type: "text", Text: req.Instructions})
	}
	pending, seenIDs := map[string]bool{}, map[string]bool{}
	manifestBytes := 0
	for _, msg := range req.Messages {
		if msg.Role != "assistant" && len(msg.ToolCalls) != 0 {
			return nil, invalidRequest("only assistant messages can contain tool calls")
		}
		if msg.Role != "tool" && msg.ToolCallID != "" {
			return nil, invalidRequest("tool-call ID is only valid on tool results")
		}
		text, err := messageText(msg, &manifestBytes)
		if err != nil {
			return nil, err
		}
		var blocks []wireBlock
		role := msg.Role
		switch role {
		case "system":
			if len(w.Messages) != 0 {
				return nil, invalidRequest("system messages must precede conversation messages")
			}
			if text == "" {
				return nil, invalidRequest("empty system message")
			}
			w.System = append(w.System, wireBlock{Type: "text", Text: text})
			continue
		case "tool":
			if !pending[msg.ToolCallID] {
				return nil, invalidRequest("tool result is duplicate or has no pending tool call")
			}
			delete(pending, msg.ToolCallID)
			role = "user"
			blocks = []wireBlock{{Type: "tool_result", ToolUseID: msg.ToolCallID, Content: &text}}
		case "user", "assistant":
			if len(pending) != 0 {
				return nil, invalidRequest("all tool results must immediately follow their assistant tool calls")
			}
			if text != "" {
				blocks = append(blocks, wireBlock{Type: "text", Text: text})
			}
			if len(msg.ToolCalls) > maxCalls {
				return nil, invalidRequest("too many assistant tool calls")
			}
			for _, call := range msg.ToolCalls {
				if !identity(call.ID) || !identity(call.Name) || seenIDs[call.ID] || !jsonObject(call.Arguments) {
					return nil, invalidRequest("tool calls require globally unique nonempty IDs, names and unambiguous JSON object input")
				}
				seenIDs[call.ID], pending[call.ID] = true, true
				blocks = append(blocks, wireBlock{Type: "tool_use", ID: call.ID, Name: call.Name, Input: call.Arguments})
			}
			if len(blocks) == 0 {
				return nil, invalidRequest("empty conversation message")
			}
		default:
			return nil, invalidRequest("unsupported message role")
		}
		// Anthropic groups all parallel tool_result blocks in one user turn.
		// Adjacent same-role text messages are also losslessly coalesced.
		if len(w.Messages) > 0 && w.Messages[len(w.Messages)-1].Role == role {
			w.Messages[len(w.Messages)-1].Content = append(w.Messages[len(w.Messages)-1].Content, blocks...)
		} else {
			w.Messages = append(w.Messages, wireMessage{Role: role, Content: blocks})
		}
	}
	if len(pending) != 0 {
		return nil, invalidRequest("history contains unresolved tool calls")
	}
	if len(w.Messages) == 0 || w.Messages[0].Role != "user" {
		return nil, invalidRequest("at least one user message must begin the conversation")
	}
	names := map[string]bool{}
	for _, tool := range req.Tools {
		if !identity(tool.Name) || names[tool.Name] || !utf8.ValidString(tool.Description) || !jsonObject(tool.Schema) {
			return nil, invalidRequest("tools require unique nonempty names and a JSON object schema")
		}
		names[tool.Name] = true
		w.Tools = append(w.Tools, wireTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Schema})
	}
	body, err := json.Marshal(w)
	if err != nil {
		return nil, invalidRequest("cannot encode request JSON")
	}
	return body, nil
}

func messageText(msg agent.Message, manifestBytes *int) (string, error) {
	if !utf8.ValidString(msg.Text) {
		return "", invalidRequest("invalid message UTF-8")
	}
	parts := []string{}
	if msg.Text != "" {
		parts = append(parts, msg.Text)
	}
	if len(msg.JSON) != 0 {
		if !validJSON(msg.JSON) {
			return "", invalidRequest("invalid message JSON")
		}
		parts = append(parts, string(msg.JSON))
	}
	if len(msg.Artifacts) != 0 {
		manifest, err := artifactManifest(msg.Artifacts)
		if err != nil {
			return "", err
		}
		*manifestBytes += len(manifest)
		if *manifestBytes > maxRequestManifestBytes {
			return "", invalidRequest("request artifact manifests exceed byte limit")
		}
		parts = append(parts, manifest)
	}
	return strings.Join(parts, "\n"), nil
}

const (
	maxArtifactsPerMessage   = 128
	maxArtifactFieldBytes    = 1024
	maxArtifactManifestBytes = 64 << 10
	maxRequestManifestBytes  = 1 << 20
)

// Explicit metadata whitelist: never dereference an ID, URL, filesystem path or
// store; retention/private storage fields cannot accidentally leak in a manifest.
func artifactManifest(artifacts []agent.Artifact) (string, error) {
	if len(artifacts) > maxArtifactsPerMessage {
		return "", invalidRequest("artifact manifest exceeds reference limit")
	}
	type entry struct {
		ID          string      `json:"id"`
		Scope       agent.Scope `json:"scope"`
		ContentType string      `json:"content_type"`
		Size        int64       `json:"size"`
		SHA256      string      `json:"sha256"`
	}
	manifest := struct {
		Version   int     `json:"version"`
		Artifacts []entry `json:"artifacts"`
	}{Version: 1, Artifacts: make([]entry, 0, len(artifacts))}
	for _, a := range artifacts {
		if strings.TrimSpace(a.ID) == "" || a.Size < 0 {
			return "", invalidRequest("artifact requires an ID and nonnegative size")
		}
		for _, field := range []string{a.ID, a.Scope.Namespace, a.Scope.Subject, a.ContentType, a.SHA256} {
			if !utf8.ValidString(field) || len(field) > maxArtifactFieldBytes {
				return "", invalidRequest("invalid or oversized artifact metadata")
			}
		}
		manifest.Artifacts = append(manifest.Artifacts, entry{ID: a.ID, Scope: a.Scope, ContentType: a.ContentType, Size: a.Size, SHA256: a.SHA256})
	}
	data, err := json.Marshal(manifest)
	if err != nil || len(data) > maxArtifactManifestBytes {
		return "", invalidRequest("artifact manifest exceeds encoded byte limit")
	}
	return "[artifact_manifest]\n" + string(data) + "\n[/artifact_manifest]", nil
}
