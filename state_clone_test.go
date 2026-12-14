package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// Reflection is confined to tests: populate and inspect every State-reachable
// field so newly added mutable fields cannot silently escape clone coverage.
func stateCloneFixtureValue(t *testing.T, typ reflect.Type, path string) reflect.Value {
	t.Helper()
	if typ == reflect.TypeOf(time.Time{}) {
		return reflect.ValueOf(time.Date(2025, 4, 5, 6, 7, 8, 9, time.UTC))
	}
	if typ == reflect.TypeOf(json.RawMessage{}) {
		return reflect.ValueOf(json.RawMessage(`{"n":9007199254740993,"s":"<>&","a":[null,true]}`))
	}
	v := reflect.New(typ).Elem()
	switch typ.Kind() {
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			v.Field(i).Set(stateCloneFixtureValue(t, typ.Field(i).Type, path+"."+typ.Field(i).Name))
		}
	case reflect.Pointer:
		v.Set(reflect.New(typ.Elem()))
		v.Elem().Set(stateCloneFixtureValue(t, typ.Elem(), path+"*"))
	case reflect.Slice:
		// The second element exercises nil optional collections/pointers nested
		// inside otherwise populated lists; the third covers non-nil empties.
		v.Set(reflect.MakeSlice(typ, 3, 3))
		v.Index(0).Set(stateCloneFixtureValue(t, typ.Elem(), path+"[0]"))
		v.Index(2).Set(stateCloneEmptyValue(typ.Elem()))
	case reflect.Map:
		if typ.Key().Kind() != reflect.String {
			t.Fatalf("new unsupported map key at %s: %v", path, typ)
		}
		v.Set(reflect.MakeMap(typ))
		key := reflect.New(typ.Key()).Elem()
		key.SetString("populated")
		v.SetMapIndex(key, stateCloneFixtureValue(t, typ.Elem(), path+"[populated]"))
		key.SetString("zero")
		v.SetMapIndex(key, reflect.Zero(typ.Elem()))
		key.SetString("empty")
		v.SetMapIndex(key, stateCloneEmptyValue(typ.Elem()))
	case reflect.Interface:
		if path != "State.StateV02.Compactions[populated].Input.Snapshot.Estimator" &&
			path != "State.StateV02.Compactions[populated].Input.Snapshot.Compressor" {
			t.Fatalf("new interface needs an explicit persistence decision: %s", path)
		}
	case reflect.String:
		v.SetString(path)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(17)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(19)
	default:
		t.Fatalf("new unsupported State field at %s: %v", path, typ)
	}
	return v
}

func stateCloneEmptyValue(typ reflect.Type) reflect.Value {
	v := reflect.New(typ).Elem()
	// Non-omitempty RawMessage cannot encode a non-nil empty buffer. Its empty
	// form is covered separately by TestStateCloneNilAndEmpty, without encoding.
	if typ == reflect.TypeOf(time.Time{}) || typ == reflect.TypeOf(json.RawMessage{}) {
		return v
	}
	switch typ.Kind() {
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			v.Field(i).Set(stateCloneEmptyValue(typ.Field(i).Type))
		}
	case reflect.Pointer:
		v.Set(reflect.New(typ.Elem()))
		v.Elem().Set(stateCloneEmptyValue(typ.Elem()))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(typ, 0, 4))
	case reflect.Map:
		v.Set(reflect.MakeMap(typ))
	}
	return v
}

func stateCloneFixture(t *testing.T) State {
	t.Helper()
	return stateCloneFixtureValue(t, reflect.TypeOf(State{}), "State").Interface().(State)
}

func stateCloneAssertDetached(t *testing.T, a, b reflect.Value, path string) {
	t.Helper()
	if a.Type() == reflect.TypeOf(time.Time{}) {
		return // time.Time and its Location are immutable through their API.
	}
	switch a.Kind() {
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			stateCloneAssertDetached(t, a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)
		}
	case reflect.Pointer:
		if a.IsNil() {
			if !b.IsNil() {
				t.Fatalf("nil pointer changed at %s", path)
			}
			return
		}
		if a.Pointer() == b.Pointer() {
			t.Fatalf("pointer aliases at %s", path)
		}
		stateCloneAssertDetached(t, a.Elem(), b.Elem(), path+"*")
	case reflect.Slice:
		if a.IsNil() != b.IsNil() {
			t.Fatalf("nil slice changed at %s", path)
		}
		if a.Len() > 0 && a.Pointer() == b.Pointer() {
			t.Fatalf("slice aliases at %s", path)
		}
		for i := 0; i < a.Len(); i++ {
			stateCloneAssertDetached(t, a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i))
		}
	case reflect.Map:
		if a.IsNil() != b.IsNil() {
			t.Fatalf("nil map changed at %s", path)
		}
		if a.IsNil() {
			return
		}
		if a.UnsafePointer() == b.UnsafePointer() {
			t.Fatalf("map aliases at %s", path)
		}
		for _, key := range a.MapKeys() {
			stateCloneAssertDetached(t, a.MapIndex(key), b.MapIndex(key), fmt.Sprintf("%s[%s]", path, key))
		}
	}
}

// Mutate every mutable path, including scalars within map values and pointers.
func stateCloneMutate(v reflect.Value) {
	if v.Type() == reflect.TypeOf(time.Time{}) {
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			stateCloneMutate(v.Field(i))
		}
	case reflect.Pointer:
		if !v.IsNil() {
			stateCloneMutate(v.Elem())
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			stateCloneMutate(v.Index(i))
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			value := reflect.New(v.Type().Elem()).Elem()
			value.Set(v.MapIndex(key))
			stateCloneMutate(value)
			v.SetMapIndex(key, value)
		}
		if !v.IsNil() {
			key := reflect.New(v.Type().Key()).Elem()
			key.SetString("mutation")
			v.SetMapIndex(key, reflect.Zero(v.Type().Elem()))
		}
	case reflect.String:
		v.SetString("mutated")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	}
}

func stateCloneJSONBaseline[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func TestStateCloneAllFieldsIntegrityAndIsolation(t *testing.T) {
	original, expected := stateCloneFixture(t), stateCloneFixture(t)
	copied := clone(original)
	if !reflect.DeepEqual(original, copied) {
		t.Fatal("State clone changed field values or nil presence")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(original), reflect.ValueOf(copied), "State")
	// Encoding must remain identical despite raw byte, time, or nil differences
	// introduced by JSON decoding in the old implementation.
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	encodedCopy, err := json.Marshal(copied)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, encodedCopy) {
		t.Fatal("persistent State JSON schema/content changed")
	}
	if !reflect.DeepEqual(stateCloneJSONBaseline(original), stateCloneJSONBaseline(copied)) {
		t.Fatal("clone changed JSON-roundtrip persisted values")
	}
	stateCloneMutate(reflect.ValueOf(&copied).Elem())
	if reflect.DeepEqual(copied, original) {
		t.Fatal("mutation coverage did not change clone")
	}
	if !reflect.DeepEqual(original, expected) {
		t.Fatal("mutating a copied field changed the source")
	}
	// Verify the opposite direction using a new, detached copy.
	copied = clone(original)
	stateCloneMutate(reflect.ValueOf(&original).Elem())
	if !reflect.DeepEqual(copied, expected) {
		t.Fatal("mutating source changed copied state")
	}
}

func TestStateCloneNilAndEmpty(t *testing.T) {
	for name, source := range map[string]State{"zero": {}, "new": NewState(), "populated": stateCloneFixture(t)} {
		t.Run(name, func(t *testing.T) {
			copied := clone(source)
			if !reflect.DeepEqual(source, copied) {
				t.Fatal("nil/empty changed")
			}
			stateCloneAssertDetached(t, reflect.ValueOf(source), reflect.ValueOf(copied), "State")
		})
	}
	// Populate optional empty collections and non-nil pointers at all reachable
	// locations rather than only checking required top-level maps.
	source := stateCloneFixture(t)
	var emptyCollections func(reflect.Value)
	emptyCollections = func(v reflect.Value) {
		if v.Type() == reflect.TypeOf(time.Time{}) {
			return
		}
		switch v.Kind() {
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				emptyCollections(v.Field(i))
			}
		case reflect.Pointer:
			if !v.IsNil() {
				emptyCollections(v.Elem())
			}
		case reflect.Slice:
			// Leave lists of records populated to reach their nested empties.
			if v.Type().Elem().Kind() == reflect.Struct {
				for i := 0; i < v.Len(); i++ {
					emptyCollections(v.Index(i))
				}
			} else {
				v.Set(reflect.MakeSlice(v.Type(), 0, 4))
			}
		case reflect.Map:
			for _, key := range v.MapKeys() {
				item := reflect.New(v.Type().Elem()).Elem()
				item.Set(v.MapIndex(key))
				emptyCollections(item)
				v.SetMapIndex(key, item)
			}
		}
	}
	emptyCollections(reflect.ValueOf(&source).Elem())
	copied := clone(source)
	if !reflect.DeepEqual(source, copied) {
		t.Fatal("nested empty collections changed into nil")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(source), reflect.ValueOf(copied), "State")
	// Empty slices must not share spare capacity with source storage.
	raw := make(json.RawMessage, 0, 16)
	copyRaw := clone(raw)
	copyRaw = append(copyRaw, 'x')
	if raw[:1][0] != 0 {
		t.Fatal("empty raw clone shared source capacity")
	}
}

func TestStateCloneRawJSONAndTimePreserved(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, {}, []byte("null"), []byte("  {\"n\":9007199254740993,\"html\":\"<>&\"} \n")} {
		copied := clone(raw)
		if !reflect.DeepEqual(raw, copied) {
			t.Fatalf("raw bytes/nil changed: %#v -> %#v", raw, copied)
		}
		if len(copied) > 0 {
			copied[0] ^= 1
			if bytes.Equal(copied, raw) {
				t.Fatal("raw clone aliases input")
			}
		}
	}
	// No serialization normalization: monotonic clock and custom location survive.
	now := time.Now()
	local := time.Date(2025, 1, 2, 3, 4, 5, 6, time.FixedZone("host-zone", 3600))
	source := NewState()
	source.Runs["r"] = Run{Input: nil, CreatedAt: now, Budget: Budget{Deadline: local}}
	copied := clone(source)
	if copied.Runs["r"].Input != nil {
		t.Fatal("nil run input became JSON null")
	}
	if copied.Runs["r"].CreatedAt != now || copied.Runs["r"].Budget.Deadline != local {
		t.Fatal("time value was normalized through JSON")
	}
	var ptr *State
	if clone(ptr) != nil {
		t.Fatal("nil State pointer changed")
	}
	ptr = &source
	copyPtr := clone(ptr)
	if copyPtr == ptr {
		t.Fatal("State pointer aliases")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(ptr), reflect.ValueOf(copyPtr), "State*")
}

func TestStateCloneSharedInputBuffersAreDetachedPerField(t *testing.T) {
	raw := json.RawMessage(`{"same":true}`)
	message := Message{JSON: raw, ToolCalls: []ToolCall{{Arguments: raw}}}
	source := NewState()
	source.Runs["r"] = Run{Input: raw, Messages: []Message{message}, Definition: AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{ResourceLimits: raw}}}
	source.Sessions["s"] = SessionRecord{Messages: []Message{message}}
	source.Operations["o"] = Operation{Arguments: raw, Result: ToolResult{JSON: raw}}
	copied := clone(source)
	run := copied.Runs["r"]
	run.Input[0] = '['
	for name, value := range map[string]json.RawMessage{
		"source":              raw,
		"definition":          run.Definition.ResourceLimits,
		"run message":         run.Messages[0].JSON,
		"run tool call":       run.Messages[0].ToolCalls[0].Arguments,
		"session message":     copied.Sessions["s"].Messages[0].JSON,
		"operation arguments": copied.Operations["o"].Arguments,
		"operation result":    copied.Operations["o"].Result.JSON,
	} {
		if value[0] != '{' {
			t.Fatalf("shared raw buffer still aliases in %s", name)
		}
	}
	store := NewMemoryStore()
	defer store.Close()
	if err := store.Update(context.Background(), func(s *State) error {
		s.Runs["nil"] = Run{Input: nil}
		s.Operations["nil"] = Operation{Arguments: nil}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Runs["nil"].Input != nil || loaded.Operations["nil"].Arguments != nil {
		t.Fatal("transaction turned absent raw JSON into explicit null")
	}
}

func TestStateCloneFastRunAndMessages(t *testing.T) {
	source := stateCloneFixture(t)
	run := source.Runs["populated"]
	copiedRun := clone(run)
	if !reflect.DeepEqual(run, copiedRun) {
		t.Fatal("Run integrity")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(run), reflect.ValueOf(copiedRun), "Run")
	messages := run.Messages
	copiedMessages := clone(messages)
	if !reflect.DeepEqual(messages, copiedMessages) {
		t.Fatal("messages integrity")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(messages), reflect.ValueOf(copiedMessages), "Messages")
	message := messages[0]
	copiedMessage := clone(message)
	stateCloneAssertDetached(t, reflect.ValueOf(message), reflect.ValueOf(copiedMessage), "Message")
	var nilMessages []Message
	if clone(nilMessages) != nil || clone([]Message{}) == nil {
		t.Fatal("message slice nil/empty changed")
	}
	request := source.Requests["populated"].Request
	copyRequest := clone(request)
	if !reflect.DeepEqual(request, copyRequest) {
		t.Fatal("request integrity")
	}
	stateCloneAssertDetached(t, reflect.ValueOf(request), reflect.ValueOf(copyRequest), "ModelRequest")
	copyRequest.Snapshot.Checklist[0] = "changed"
	if request.Snapshot.Checklist[0] == "changed" {
		t.Fatal("StepSnapshot Checklist aliases source")
	}
	for _, checklist := range [][]string{nil, {}} {
		r := ModelRequest{Snapshot: &StepSnapshot{Checklist: checklist}}
		if !reflect.DeepEqual(r, clone(r)) {
			t.Fatal("StepSnapshot Checklist nil/empty changed")
		}
	}
	if clone(ModelRequest{}).Snapshot != nil {
		t.Fatal("nil StepSnapshot changed")
	}
}

type stateCloneLockedEstimator struct{ mu sync.Mutex }

func (*stateCloneLockedEstimator) Estimate(ModelRequest) (int64, error) {
	panic("plugin must not execute")
}

type stateCloneLockedCompressor struct{ mu sync.Mutex }

func (*stateCloneLockedCompressor) BuildRequest(CompactionInput) (ModelRequest, error) {
	panic("plugin must not execute")
}
func (*stateCloneLockedCompressor) ParseResponse(ModelResponse) (ContextSummary, error) {
	panic("plugin must not execute")
}

func TestStateCloneLivePluginsPreserveIdentityAndDetachData(t *testing.T) {
	var typedNilEstimator *stateCloneLockedEstimator
	var typedNilCompressor *stateCloneLockedCompressor
	for name, snapshot := range map[string]ContextSnapshot{
		"estimator":            {Estimator: &stateCloneLockedEstimator{}},
		"compressor":           {Compressor: &stateCloneLockedCompressor{}},
		"typed-nil-estimator":  {Estimator: typedNilEstimator},
		"typed-nil-compressor": {Compressor: typedNilCompressor},
	} {
		t.Run(name, func(t *testing.T) {
			snapshot.Messages = []Message{{JSON: json.RawMessage(`{"value":1}`)}}
			snapshot.Request.Snapshot = &StepSnapshot{Checklist: []string{"frozen"}}
			snapshot.OperationStates = map[OperationID]OperationState{"op": Succeeded}
			copied := clone(snapshot)
			if copied.Estimator != snapshot.Estimator || copied.Compressor != snapshot.Compressor {
				t.Fatal("live plugin identity changed")
			}
			stateCloneAssertDetached(t, reflect.ValueOf(snapshot), reflect.ValueOf(copied), "ContextSnapshot")
			copied.Messages[0].JSON[0] = '['
			copied.Request.Snapshot.Checklist[0] = "changed"
			copied.OperationStates["op"] = Denied
			if snapshot.Messages[0].JSON[0] != '{' || snapshot.Request.Snapshot.Checklist[0] != "frozen" || snapshot.OperationStates["op"] != Succeeded {
				t.Fatal("snapshot data aliased despite preserved plugin identity")
			}
			store := NewMemoryStore()
			defer store.Close()
			if err := store.Update(context.Background(), func(s *State) error {
				s.Compactions["custom"] = clone(CompactionRecord{Input: clone(CompactionInput{Snapshot: snapshot})})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			persisted := got.Compactions["custom"].Input.Snapshot
			if persisted.Estimator != snapshot.Estimator || persisted.Compressor != snapshot.Compressor {
				t.Fatal("custom in-memory compaction lost live plugin identity")
			}
			stateCloneAssertDetached(t, reflect.ValueOf(snapshot), reflect.ValueOf(persisted), "StoredContextSnapshot")
			// The persistence schema still excludes host implementations.
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(encoded, []byte("Estimator")) || bytes.Contains(encoded, []byte("Compressor\"")) {
				t.Fatal("live plugin leaked into persistent schema")
			}
		})
	}
	// Unknown unsupported types keep the old JSON failure, not a shallow copy.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("unsupported fallback did not panic")
			}
		}()
		_ = clone(struct{ F func() }{F: func() {}})
	}()
}

func TestStateCloneMemoryStoreTransactionIsolation(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	defer store.Close()
	source, expected := stateCloneFixture(t), stateCloneFixture(t)
	var escaped *State
	if err := store.Update(ctx, func(s *State) error { *s = source; escaped = s; return nil }); err != nil {
		t.Fatal(err)
	}
	stateCloneMutate(reflect.ValueOf(&source).Elem())
	stateCloneMutate(reflect.ValueOf(escaped).Elem())
	got, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatal("committed state aliases input/escaped callback")
	}
	stateCloneMutate(reflect.ValueOf(&got).Elem())
	check := func() {
		t.Helper()
		got, err := store.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) {
			t.Fatal("transaction rollback/load isolation failed")
		}
	}
	check()
	failure := errors.New("rollback")
	if err := store.Update(ctx, func(s *State) error { stateCloneMutate(reflect.ValueOf(s).Elem()); return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	check()
	cancelCtx, cancel := context.WithCancel(ctx)
	if err := store.Update(cancelCtx, func(s *State) error { stateCloneMutate(reflect.ValueOf(s).Elem()); cancel(); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	check()
	func() {
		defer func() {
			if recover() != "callback panic" {
				t.Error("callback panic changed")
			}
		}()
		_ = store.Update(ctx, func(s *State) error { stateCloneMutate(reflect.ValueOf(s).Elem()); panic("callback panic") })
	}()
	check()
}

func TestStateCloneMemoryStoreConcurrentIsolation(t *testing.T) {
	store := NewMemoryStore()
	defer store.Close()
	if err := store.Update(context.Background(), func(s *State) error { *s = stateCloneFixture(t); return nil }); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				s, err := store.Load(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				// A concurrent mutator of a returned snapshot must not race with
				// cloning committed state or another consumer's detached snapshot.
				stateCloneMutate(reflect.ValueOf(&s).Elem())
				var escaped *State
				if err := store.Update(context.Background(), func(s *State) error { s.NextCursor++; escaped = s; return nil }); err != nil {
					t.Error(err)
					return
				}
				stateCloneMutate(reflect.ValueOf(escaped).Elem())
			}
		}()
	}
	wg.Wait()
	got, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	expected := stateCloneFixture(t)
	expected.NextCursor += 8 * 20
	if !reflect.DeepEqual(got, expected) {
		t.Fatal("concurrent consumer leaked mutation into committed state")
	}
}
