package sqlite

import (
	"encoding/json"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestCapabilityOptionalContainersAndCorruption(t *testing.T) {
	base := agent.NewState()
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err = json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	// A genuine pre-extension schema-2 snapshot omits both additive containers.
	delete(object, "capabilities")
	delete(object, "tree_contexts")
	old, _ := json.Marshal(object)
	if _, err = decodeState(old, schemaVersion); err != nil {
		t.Fatalf("old v0.8.2 snapshot rejected: %v", err)
	}
	for _, name := range []string{"capabilities", "tree_contexts"} {
		for _, value := range []string{`null`, `[]`, `"bad"`} {
			object[name] = json.RawMessage(value)
			bad, _ := json.Marshal(object)
			if _, err = decodeState(bad, schemaVersion); err == nil {
				t.Fatalf("corrupt %s=%s accepted", name, value)
			}
		}
		delete(object, name)
	}
	object["capabilities"] = json.RawMessage(`{" K ":[{"run_id":"missing","verified":true}]}`)
	bad, _ := json.Marshal(object)
	if _, err = decodeState(bad, schemaVersion); err == nil {
		t.Fatal("invalid capability producer accepted")
	}
	delete(object, "capabilities")
	object["tree_contexts"] = json.RawMessage(`{"missing-root":{"summary":"data"}}`)
	bad, _ = json.Marshal(object)
	if _, err = decodeState(bad, schemaVersion); err == nil {
		t.Fatal("invalid tree context owner accepted")
	}
}
