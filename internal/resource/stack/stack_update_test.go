// ABOUTME: Unit tests for zenfra_stack Update: one write per apply, routed by what changed.
// ABOUTME: Covers the source route, the general PUT, refusals, the refresh after a write error and the read-back.
package stack

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/zenfra/terraform-provider-zenfra/internal/zenfraclient"
)

const (
	sourcePath  = "/api/v1/stacks/stack-1/source"
	generalPath = "/api/v1/stacks/stack-1"
	newRef      = "dev"
	newName     = "renamed"
)

// stackModel maps the labels fixture, changed by change, the way state
// holds it, so a planned model differs from the prior one only where the
// test changes it.
func stackModel(t *testing.T, change func(s *zenfraclient.Stack)) *StackModel {
	t.Helper()
	s := labelsFixture(nil)
	if change != nil {
		change(s)
	}
	model, diags := mapStackToState(context.Background(), s, types.SetNull(types.StringType))
	if diags.HasError() {
		t.Fatal(diags)
	}
	return model
}

func refDev(s *zenfraclient.Stack) { s.Source.RawGit.Ref.Name = newRef }

func keysOf(body map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func stateOf(t *testing.T, schemaResp resource.SchemaResponse, model *StackModel) tfsdk.State {
	t.Helper()
	state := tfsdk.State{Schema: schemaResp.Schema}
	if d := state.Set(context.Background(), model); d.HasError() {
		t.Fatal(d)
	}
	return state
}

// assertStateIsAPI compares the response state with what the fake API holds.
func assertStateIsAPI(t *testing.T, schemaResp resource.SchemaResponse, got tfsdk.State, fake *fakeStackAPI, labels types.Set) {
	t.Helper()
	fake.mu.Lock()
	want, diags := mapStackToState(context.Background(), fake.stack, labels)
	fake.mu.Unlock()
	if diags.HasError() {
		t.Fatal(diags)
	}
	if !got.Raw.Equal(stateOf(t, schemaResp, want).Raw) {
		t.Errorf("state = %v\nwant the API's = %v", got.Raw, stateOf(t, schemaResp, want).Raw)
	}
}

func assertStateIs(t *testing.T, schemaResp resource.SchemaResponse, got tfsdk.State, want *StackModel) {
	t.Helper()
	if !got.Raw.Equal(stateOf(t, schemaResp, want).Raw) {
		t.Errorf("state = %v\nwant = %v", got.Raw, stateOf(t, schemaResp, want).Raw)
	}
}

func assertPaths(t *testing.T, fake *fakeStackAPI, want ...string) {
	t.Helper()
	if !slices.Equal(fake.paths, want) {
		t.Fatalf("writes = %v, want %v", fake.paths, want)
	}
}

func assertKeys(t *testing.T, body map[string]json.RawMessage, want ...string) {
	t.Helper()
	if got := keysOf(body); !slices.Equal(got, want) {
		t.Errorf("body keys = %v, want %v", got, want)
	}
}

// onlyError returns the one error diagnostic.
func onlyError(t *testing.T, diags diag.Diagnostics) diag.Diagnostic {
	t.Helper()
	errs := diags.Errors()
	if len(errs) != 1 {
		t.Fatalf("errors = %v, want exactly one", diags)
	}
	return errs[0]
}

func stateRef(t *testing.T, state tfsdk.State) string {
	t.Helper()
	ctx := context.Background()
	var model StackModel
	if d := state.Get(ctx, &model); d.HasError() {
		t.Fatal(d)
	}
	var sm SourceModel
	if d := model.Source.As(ctx, &sm, basetypes.ObjectAsOptions{}); d.HasError() {
		t.Fatal(d)
	}
	source, d := buildSourceFromModel(ctx, &sm)
	if d.HasError() {
		t.Fatal(d)
	}
	return source.RawGit.Ref.Name
}

// runRead runs Read the way the framework does, the response seeded with
// the request state.
func runRead(t *testing.T, r *StackResource, schemaResp resource.SchemaResponse, prior tfsdk.State) tfsdk.State {
	t.Helper()
	resp := resource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema, Raw: prior.Raw.Copy()}}
	r.Read(context.Background(), resource.ReadRequest{State: prior}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics)
	}
	return resp.State
}

func TestUpdate_SourceAloneGoesToTheSourceRoute(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	got := runUpdate(t, r, schemaResp, stackModel(t, nil), stackModel(t, refDev))

	assertPaths(t, fake, sourcePath)
	assertKeys(t, fake.writes[0], "source")
	if ref := stateRef(t, stateOf(t, schemaResp, got)); ref != newRef {
		t.Errorf("state ref = %q, want dev", ref)
	}
}

func TestUpdate_SourceAndNameGoToOneGeneralPUT(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	got := runUpdate(t, r, schemaResp, stackModel(t, nil), stackModel(t, func(s *zenfraclient.Stack) {
		refDev(s)
		s.Name = newName
	}))

	assertPaths(t, fake, generalPath)
	assertKeys(t, fake.writes[0], "name", "source")
	if ref := stateRef(t, stateOf(t, schemaResp, got)); ref != newRef || got.Name.ValueString() != newName {
		t.Errorf("state ref, name = %q, %q; want dev, renamed", ref, got.Name.ValueString())
	}
}

func TestUpdate_SourceAndLabelsRemovedGoToOneGeneralPUT(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, []string{"prod"})
	prior := stackModel(t, nil)
	prior.Labels = labelSet("prod")
	got := runUpdate(t, r, schemaResp, prior, stackModel(t, refDev))

	assertPaths(t, fake, generalPath)
	assertKeys(t, fake.writes[0], "labels", "source")
	if string(fake.writes[0]["labels"]) != "[]" {
		t.Errorf("labels sent = %s, want []", fake.writes[0]["labels"])
	}
	if ref := stateRef(t, stateOf(t, schemaResp, got)); ref != newRef || !got.Labels.IsNull() {
		t.Errorf("state ref, labels = %q, %v; want dev, null", ref, got.Labels)
	}
}

func TestUpdate_NameAloneSendsNoSource(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	got := runUpdate(t, r, schemaResp, stackModel(t, nil), stackModel(t, func(s *zenfraclient.Stack) { s.Name = newName }))

	assertPaths(t, fake, generalPath)
	assertKeys(t, fake.writes[0], "name")
	if ref := stateRef(t, stateOf(t, schemaResp, got)); ref != testRefName || got.Name.ValueString() != newName {
		t.Errorf("state ref, name = %q, %q; want %s, %s", ref, got.Name.ValueString(), testRefName, newName)
	}
}

// Routing is by semantic change: removing worker_pool_id counts as a change
// of another attribute (decision 1). Only the route is asserted; what the
// removal sends is a separate bug (decision 10).
func TestUpdate_SourceAndWorkerPoolRemovalGoToTheGeneralPUT(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	pool := "pool-1"
	fake.set(func(f *fakeStackAPI) { f.stack.WorkerPoolID = &pool })
	prior := stackModel(t, func(s *zenfraclient.Stack) { s.WorkerPoolID = &pool })
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, refDev))

	assertPaths(t, fake, generalPath)
	if _, ok := fake.writes[0]["source"]; !ok {
		t.Errorf("body keys = %v, want source among them", keysOf(fake.writes[0]))
	}
	if resp.Diagnostics.HasError() {
		t.Errorf("Update: %v", resp.Diagnostics)
	}
}

func TestUpdate_GeneralPUTRefusedWithSourceNamesTheRoles(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	fake.set(func(f *fakeStackAPI) { f.refuseUpdate = http.StatusForbidden })
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, func(s *zenfraclient.Stack) {
		refDev(s)
		s.Name = newName
	}))

	assertPaths(t, fake, generalPath)
	e := onlyError(t, resp.Diagnostics)
	if e.Summary() != "Error Updating Stack" ||
		!strings.Contains(e.Detail(), "needs Admin on the stack's space") ||
		!strings.Contains(e.Detail(), "a source change alone needs Write") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	if fake.gets != 1 {
		t.Errorf("GETs = %d, want 1 (the refresh after the write error)", fake.gets)
	}
	assertStateIsAPI(t, schemaResp, resp.State, fake, prior.Labels)
	if fake.stack.Name != "app" || fake.stack.Source.RawGit.Ref.Name != testRefName {
		t.Errorf("API holds %q, %q; the refused write changed it", fake.stack.Name, fake.stack.Source.RawGit.Ref.Name)
	}
}

func TestUpdate_SourceRouteRefusedHasNoRoleSentence(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	fake.set(func(f *fakeStackAPI) { f.refuseSource = http.StatusForbidden })
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, refDev))

	assertPaths(t, fake, sourcePath)
	e := onlyError(t, resp.Diagnostics)
	if e.Summary() != "Error Updating Stack Source" || strings.Contains(e.Detail(), "Admin") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	assertStateIsAPI(t, schemaResp, resp.State, fake, prior.Labels)
	if ref := stateRef(t, resp.State); ref != testRefName {
		t.Errorf("state ref = %q, want main", ref)
	}
}

// A 200 whose body does not decode is a write error, but the API saved the
// change: the refresh records it (decision 7).
func TestUpdate_MalformedSuccessRecordsWhatTheAPISaved(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	fake.set(func(f *fakeStackAPI) { f.malformedUpdate = true })
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, func(s *zenfraclient.Stack) {
		refDev(s)
		s.Name = newName
	}))

	assertPaths(t, fake, generalPath)
	e := onlyError(t, resp.Diagnostics)
	if e.Summary() != "Error Updating Stack" || !strings.Contains(e.Detail(), "did not complete") ||
		strings.Contains(e.Detail(), "nothing was saved") || strings.Contains(e.Detail(), "not saved") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	assertStateIsAPI(t, schemaResp, resp.State, fake, prior.Labels)
	var got StackModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if ref := stateRef(t, resp.State); ref != newRef || got.Name.ValueString() != newName {
		t.Errorf("state ref, name = %q, %q; want the saved dev, renamed", ref, got.Name.ValueString())
	}
}

func TestUpdate_RefusedAndRefreshFailedKeepsThePriorState(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	fake.set(func(f *fakeStackAPI) {
		f.refuseSource = http.StatusForbidden
		f.failGet = true
	})
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, refDev))

	assertPaths(t, fake, sourcePath)
	e := onlyError(t, resp.Diagnostics)
	if e.Summary() != "Error Updating Stack Source" || !strings.Contains(e.Detail(), "did not complete") ||
		!strings.Contains(e.Detail(), "could not be refreshed") || !strings.Contains(e.Detail(), "prior state was kept") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	if fake.gets != 1 {
		t.Errorf("GETs = %d, want 1", fake.gets)
	}
	assertStateIs(t, schemaResp, resp.State, prior)
}

func TestUpdate_SavedButReadBackFailedKeepsThePriorState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		change func(s *zenfraclient.Stack)
		path   string
	}{
		{name: "source route", change: refDev, path: sourcePath},
		{name: "general PUT", change: func(s *zenfraclient.Stack) { refDev(s); s.Name = newName }, path: generalPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, fake, schemaResp := newLabelsHarness(t, nil)
			fake.set(func(f *fakeStackAPI) { f.failGet = true })
			prior := stackModel(t, nil)
			resp := updateResponse(t, r, schemaResp, prior, stackModel(t, tt.change))

			assertPaths(t, fake, tt.path)
			e := onlyError(t, resp.Diagnostics)
			if e.Summary() != "Error Reading Updated Stack" || !strings.Contains(e.Detail(), "was saved") {
				t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
			}
			if fake.gets != 1 {
				t.Errorf("GETs = %d, want 1 (no refresh after a saved write)", fake.gets)
			}
			assertStateIs(t, schemaResp, resp.State, prior)

			fake.set(func(f *fakeStackAPI) { f.failGet = false })
			if ref := stateRef(t, runRead(t, r, schemaResp, resp.State)); ref != newRef {
				t.Errorf("ref after the next refresh = %q, want dev", ref)
			}
		})
	}
}

// Only space_id differs: it is not a routed attribute (decision 11).
func TestUpdate_NoRoutedChangeMakesNoWrite(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, func(s *zenfraclient.Stack) { s.SpaceID = "space-2" }))

	assertPaths(t, fake)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics)
	}
	assertStateIsAPI(t, schemaResp, resp.State, fake, prior.Labels)
}

func TestUpdate_NoRoutedChangeAndReadFailedClaimsNoSave(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	fake.set(func(f *fakeStackAPI) { f.failGet = true })
	prior := stackModel(t, nil)
	resp := updateResponse(t, r, schemaResp, prior, stackModel(t, func(s *zenfraclient.Stack) { s.SpaceID = "space-2" }))

	assertPaths(t, fake)
	e := onlyError(t, resp.Diagnostics)
	if e.Summary() != "Error Reading Stack" || strings.Contains(e.Detail(), "saved") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	assertStateIs(t, schemaResp, resp.State, prior)
}

// Every request value is built before the first network call (decision 5):
// a labels value that does not decode stops the apply before the source
// write, although the source is decoded first.
func TestUpdate_DecodeErrorMakesNoWrite(t *testing.T) {
	t.Parallel()

	r, fake, schemaResp := newLabelsHarness(t, nil)
	planned := stackModel(t, refDev)
	planned.Labels = types.SetValueMust(types.StringType, []attr.Value{types.StringUnknown()})
	resp := updateResponse(t, r, schemaResp, stackModel(t, nil), planned)

	if !resp.Diagnostics.HasError() {
		t.Fatal("Update: want a decode error")
	}
	assertPaths(t, fake)
	if fake.gets != 0 {
		t.Errorf("GETs = %d, want 0", fake.gets)
	}
}
