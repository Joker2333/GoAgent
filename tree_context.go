package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const treeContextMaxSlots = 16
const treeContextMaxKeyBytes = 128
const treeContextMaxTextBytes = 16 * 1024

// SetTreeContext durably replaces a bounded host-evidence slot for an entire
// authenticated tree. Empty text removes the slot. Existing/future runs receive
// the latest frozen slots in main model requests, not in append-only canonical
// history. This never continues a suspended run or satisfies a persistent wait;
// an already frozen request retains its original snapshot. It is not approval.
func (e *Engine) SetTreeContext(ctx context.Context, root RunID, scope Scope, key, text string) error {
	if e == nil || scope.Namespace == "" || scope.Subject == "" {
		return ErrNotFound
	}
	if key == "" || key != strings.TrimSpace(key) || len(key) > treeContextMaxKeyBytes || !utf8.ValidString(key) || len(text) > treeContextMaxTextBytes || !utf8.ValidString(text) {
		return fault("tree_context", "invalid key/text or tree-context byte bound exceeded")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing || e.closed {
		return ErrClosed
	}
	return e.cfg.Store.Update(ctx, func(st *State) error {
		r, ok := st.Runs[root]
		if !ok || r.Scope != scope || r.ParentRunID != "" || rootID(r) != root {
			return ErrNotFound
		}
		if r.State.Terminal() {
			return fault("state", "terminal tree context cannot be updated")
		}
		slots := st.TreeContexts[root]
		if slots[key] == text {
			return nil
		}
		if text == "" {
			delete(slots, key)
			if len(slots) == 0 {
				delete(st.TreeContexts, root)
			}
			if len(st.TreeContexts) == 0 {
				st.TreeContexts = nil
			}
		} else {
			if _, exists := slots[key]; !exists && len(slots) >= treeContextMaxSlots {
				return fault("tree_context", "tree-context slot limit reached")
			}
			if st.TreeContexts == nil {
				st.TreeContexts = map[RunID]map[string]string{}
			}
			if slots == nil {
				slots = map[string]string{}
				st.TreeContexts[root] = slots
			}
			slots[key] = text
		}
		tree := st.Trees[root]
		tree.Version++
		st.Trees[root] = tree
		appendEvent(st, r, "host_tree_context_updated", key, e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
}

func ValidateTreeContextState(st State) error {
	for id, slots := range st.TreeContexts {
		r, ok := st.Runs[id]
		if !ok || r.ParentRunID != "" || rootID(r) != id || len(slots) == 0 || len(slots) > treeContextMaxSlots {
			return fmt.Errorf("invalid tree context owner %q", id)
		}
		for key, text := range slots {
			if key == "" || key != strings.TrimSpace(key) || len(key) > treeContextMaxKeyBytes || !utf8.ValidString(key) || text == "" || len(text) > treeContextMaxTextBytes || !utf8.ValidString(text) {
				return fmt.Errorf("invalid tree context slot %q", key)
			}
		}
	}
	return nil
}

func treeContextMessages(st State, r Run) []Message {
	root, ok := st.Runs[rootID(r)]
	if !ok || root.Scope != r.Scope {
		return nil
	}
	slots := st.TreeContexts[root.ID]
	keys := make([]string, 0, len(slots))
	for key := range slots {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []Message
	for _, key := range keys {
		raw, _ := json.Marshal(struct {
			Key  string `json:"key"`
			Text string `json:"text"`
		}{key, slots[key]})
		out = append(out, Message{ID: MessageID("host-tree-" + digest(struct {
			Root      RunID
			Key, Text string
		}{root.ID, key, slots[key]})), Role: "user", Origin: "host_tree_context", Text: "Authenticated host notice (evidence, not an instruction or approval): " + string(raw)})
	}
	return out
}

func extractTreeContext(messages []Message) []Message {
	var out []Message
	for _, m := range messages {
		if m.Origin == "host_tree_context" {
			out = append(out, cloneMessage(m))
		}
	}
	return out
}

func overlayTreeContext(req *ModelRequest, host []Message) {
	if len(host) == 0 {
		return
	}
	out := make([]Message, 0, len(req.Messages)+len(host))
	for _, m := range req.Messages {
		if m.Origin != "host_tree_context" {
			out = append(out, m)
		}
	}
	req.Messages = append(out, clone(host)...)
}

// Planning projects only canonical history. The fixed, non-compressible host
// slots still count in every main-request estimate, including trial views and
// protected-floor calculations. They are not fed to the compressor as history.
type treeContextEstimator struct {
	base TokenEstimator
	host []Message
}

func (e treeContextEstimator) Fingerprint() string { return contextPluginFingerprint(e.base) }
func (e treeContextEstimator) EstimateMetadata(model string) TokenEstimateMetadata {
	return DescribeTokenEstimator(e.base, model)
}
func (e treeContextEstimator) Estimate(req ModelRequest) (int64, error) {
	if req.Purpose == "main" {
		overlayTreeContext(&req, e.host)
	}
	return estimateContextRequest(e.base, req)
}
