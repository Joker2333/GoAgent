# Anthropic API 定稿

```go
package anthropic

type Config struct {
    BaseURL string // default https://api.anthropic.com/v1; appends /messages
    APIKey string
    Model string // overridden by agent.ModelRequest.Model
    Client *http.Client // shallow copy; redirects forcibly disabled
    MaxRetries int // must be zero; exactly one attempt
    APIVersion string // default 2023-06-01; explicit override supported
}
func New(Config) (*Model, error)
// *Model implements agent.Model
// HTTPError: StatusCode int, ProviderRequestID string, Retryable bool
```

Uses standard-library net/http only. MaxOutputTokens=0 defaults to 4096 because Anthropic requires max_tokens. Text is display-only, native tool_use becomes Calls only after framed message_stop and full validation. Supports instructions/system, text/JSON, complete assistant-tool result history pairing, metadata-only bounded artifact manifests. Unsupported thinking/vision/server-tools/refusal/truncation fail closed. No body fetching or runtime execution.
