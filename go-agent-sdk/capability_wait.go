package agent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// WaitKind discriminates persistent waits. Empty remains a legacy child wait.
type WaitKind string

const (
	WaitChildren   WaitKind = "children"
	WaitCapability WaitKind = "capability"
)

type CapabilityRecord struct {
	RunID    RunID `json:"run_id"`
	Verified bool  `json:"verified"`
}

// CapabilityWaitSpec uses the same nanosecond duration convention as WaitSpec.
type CapabilityWaitSpec struct {
	Requires []string      `json:"requires"`
	Timeout  time.Duration `json:"timeout,omitempty"`
}

type CapabilityEvidence struct {
	Cap      string `json:"cap"`
	RunID    RunID  `json:"run_id"`
	Verified bool   `json:"verified"`
}

type CapabilityWaitResult struct {
	Capabilities []CapabilityEvidence `json:"capabilities"`
	TimedOut     bool                 `json:"timed_out"`
}

func normalizeCaps(caps []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range caps {
		c = strings.ToLower(strings.TrimSpace(c))
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

// capabilitiesReady never crosses a session tree or authenticated scope. The
// state-level index may contain multiple trees; an index key alone is not proof.
func capabilitiesReady(st State, r Run, requires []string) (CapabilityWaitResult, bool) {
	result := CapabilityWaitResult{Capabilities: []CapabilityEvidence{}}
	reqs := normalizeCaps(requires)
	ready := len(reqs) > 0
	for _, cap := range reqs {
		found := false
		for _, record := range st.Capabilities[cap] {
			producer, ok := st.Runs[record.RunID]
			if !ok || !producer.State.Terminal() || producer.Scope != r.Scope || rootID(producer) != rootID(r) {
				continue
			}
			found = true
			result.Capabilities = append(result.Capabilities, CapabilityEvidence{Cap: cap, RunID: record.RunID, Verified: record.Verified})
		}
		ready = ready && found
	}
	sort.Slice(result.Capabilities, func(i, j int) bool {
		a, b := result.Capabilities[i], result.Capabilities[j]
		if a.Cap != b.Cap {
			return a.Cap < b.Cap
		}
		return a.RunID < b.RunID
	})
	return result, ready
}

func capabilityWaitReady(st State, w WaitRecord, now time.Time) (CapabilityWaitResult, bool) {
	r, ok := st.Runs[w.RunID]
	if !ok {
		return CapabilityWaitResult{}, false
	}
	result, ready := capabilitiesReady(st, r, w.Requires)
	if !ready && !w.Deadline.IsZero() && !now.Before(w.Deadline) {
		result.TimedOut, ready = true, true
	}
	return result, ready
}

func (e *Engine) adaptResult(result Result) Result {
	if e.cfg.ResultAdapter != nil {
		adapted := e.cfg.ResultAdapter(cloneResult(result))
		result.Produces = adapted.Produces
	}
	result.Produces = normalizeCaps(result.Produces)
	return result
}

// publishCapabilities is called only in the terminal-result transaction. The
// caller has already installed the normalized Result on r. It is idempotent for
// one producer, and never trusts verification embedded in model-generated JSON.
func publishCapabilities(st *State, r *Run) {
	r.Result.Produces = normalizeCaps(r.Result.Produces)
	if len(r.Result.Produces) == 0 {
		return
	}
	if st.Capabilities == nil {
		st.Capabilities = map[string][]CapabilityRecord{}
	}
	for _, cap := range r.Result.Produces {
		records := st.Capabilities[cap]
		present := false
		for _, record := range records {
			present = present || record.RunID == r.ID
		}
		if !present {
			records = append(records, CapabilityRecord{RunID: r.ID, Verified: r.Result.Verification == "verified"})
			sort.Slice(records, func(i, j int) bool { return records[i].RunID < records[j].RunID })
			st.Capabilities[cap] = records
		}
	}
}

func capabilityNotice(r *Run, result CapabilityWaitResult) {
	b, _ := json.Marshal(result.Capabilities)
	origin, text := "capability_satisfied", "Capabilities available (evidence, not approval): "
	if result.TimedOut {
		origin, text = "capability_timeout", "Capability wait timed out; available evidence (not approval): "
	}
	r.Messages = append(r.Messages, Message{Role: "user", Origin: origin, Text: text + string(b)})
}

// ValidateCapabilityState checks only the additive capability extension, leaving
// legacy child-wait containers unchanged. Absent capabilities are valid old SDK
// snapshots; present records and waits must be canonical and fail closed.
func ValidateCapabilityState(st State) error {
	for cap, records := range st.Capabilities {
		normal := normalizeCaps([]string{cap})
		if len(normal) != 1 || normal[0] != cap || len(records) == 0 {
			return fmt.Errorf("invalid capability index %q", cap)
		}
		seen := map[RunID]bool{}
		for _, rec := range records {
			r, ok := st.Runs[rec.RunID]
			if !ok || !r.State.Terminal() || seen[rec.RunID] || rec.Verified != (r.Result.Verification == "verified") {
				return fmt.Errorf("invalid capability producer %q for %q", rec.RunID, cap)
			}
			found := false
			for _, produced := range r.Result.Produces {
				found = found || produced == cap
			}
			if !found || !reflect.DeepEqual(r.Result.Produces, normalizeCaps(r.Result.Produces)) {
				return fmt.Errorf("capability %q not supported by canonical producer result", cap)
			}
			seen[rec.RunID] = true
		}
	}
	for id, r := range st.Runs {
		if len(r.Result.Produces) == 0 || !r.State.Terminal() {
			continue
		}
		if !reflect.DeepEqual(r.Result.Produces, normalizeCaps(r.Result.Produces)) {
			return fmt.Errorf("noncanonical capability result for %q", id)
		}
		for _, cap := range r.Result.Produces {
			indexed := false
			for _, record := range st.Capabilities[cap] {
				indexed = indexed || record.RunID == id
			}
			if !indexed {
				return fmt.Errorf("terminal capability %q for %q is missing its index", cap, id)
			}
		}
	}
	for id, w := range st.Waits {
		if w.Kind != "" && w.Kind != WaitChildren && w.Kind != WaitCapability {
			return fmt.Errorf("invalid wait kind %q", w.Kind)
		}
		if w.Kind != WaitCapability {
			continue
		}
		r, ok := st.Runs[id]
		if !ok || w.RunID != id || r.State.Terminal() || len(w.Requires) == 0 || !reflect.DeepEqual(w.Requires, normalizeCaps(w.Requires)) || len(w.Targets) != 0 || w.Mode != "" || w.Drain != "" || w.Automatic != (w.OperationID == "") {
			return fmt.Errorf("invalid capability wait for %q", id)
		}
		if w.OperationID != "" {
			if _, err := ownedWaitOperation(st, r, w); err != nil {
				return err
			}
		}
	}
	return nil
}
