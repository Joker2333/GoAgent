package openai

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

const (
	maxArtifactsPerMessage   = 128
	maxArtifactFieldBytes    = 1024
	maxArtifactManifestBytes = 64 << 10
	maxRequestManifestBytes  = 1 << 20
	artifactManifestPrefix   = "[artifact_manifest]\n"
	artifactManifestSuffix   = "\n[/artifact_manifest]"
)

// Deliberately not agent.Artifact: fields not explicitly supported by this wire
// protocol (including future private provider/storage fields) must not escape.
// All reference metadata is present, including zero values, without truncation.
// A manifest is data, not a permission grant. Reading requires the runtime's
// separately authorized read_artifact tool; no filesystem/network access occurs.
type manifestArtifact struct {
	ID    string `json:"id"`
	Scope struct {
		Namespace string `json:"namespace"`
		Subject   string `json:"subject"`
	} `json:"scope"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

func artifactManifest(artifacts []agent.Artifact) (string, error) {
	if len(artifacts) > maxArtifactsPerMessage {
		return "", invalidRequest("artifact manifest exceeds reference limit")
	}
	manifest := struct {
		Version   int                `json:"version"`
		Artifacts []manifestArtifact `json:"artifacts"`
	}{Version: 1, Artifacts: make([]manifestArtifact, 0, len(artifacts))}
	for _, artifact := range artifacts {
		if strings.TrimSpace(artifact.ID) == "" || artifact.Size < 0 {
			return "", invalidRequest("artifact requires a nonempty ID and nonnegative size")
		}
		for _, field := range []string{artifact.ID, artifact.Scope.Namespace, artifact.Scope.Subject, artifact.ContentType, artifact.SHA256} {
			if !utf8.ValidString(field) || len(field) > maxArtifactFieldBytes {
				return "", invalidRequest("artifact metadata field is invalid UTF-8 or exceeds byte limit")
			}
		}
		entry := manifestArtifact{ID: artifact.ID, ContentType: artifact.ContentType, Size: artifact.Size, SHA256: artifact.SHA256}
		entry.Scope.Namespace, entry.Scope.Subject = artifact.Scope.Namespace, artifact.Scope.Subject
		manifest.Artifacts = append(manifest.Artifacts, entry)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil || len(encoded) > maxArtifactManifestBytes {
		return "", invalidRequest("artifact manifest exceeds encoded byte limit")
	}
	return artifactManifestPrefix + string(encoded) + artifactManifestSuffix, nil
}
