// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	fwschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func resourceSchema(t *testing.T, r resource.Resource) fwschema.Schema {
	t.Helper()
	resp := &resource.SchemaResponse{}
	r.Schema(context.Background(), resource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics)
	}
	if d := resp.Schema.ValidateImplementation(context.Background()); d.HasError() {
		t.Fatalf("schema implementation: %v", d)
	}
	return resp.Schema
}

func waitTargetTypes(t *testing.T, s fwschema.Schema) map[string]attr.Type {
	t.Helper()
	ot, ok := s.Attributes["target"].GetType().(basetypes.ObjectType)
	if !ok {
		t.Fatal("target is not an object")
	}
	return ot.AttrTypes
}

func waitTarget(t *testing.T, s fwschema.Schema, typ, id string, pct types.Int64) types.Object {
	t.Helper()
	o, d := types.ObjectValueFrom(context.Background(), waitTargetTypes(t, s), waitTargetModel{
		Type: types.StringValue(typ), ID: types.StringValue(id), MinSuccessfulInstancesPercent: pct,
	})
	if d.HasError() {
		t.Fatal(d)
	}
	return o
}

func waitModel(t *testing.T, s fwschema.Schema) waitConditionModel {
	t.Helper()
	return waitConditionModel{
		ID:           types.StringUnknown(),
		HandleID:     types.StringValue("b/" + testKey),
		SignalCount:  types.Int64Value(1),
		Timeout:      types.Int64Value(1),
		Target:       types.ObjectNull(waitTargetTypes(t, s)),
		Data:         types.StringUnknown(),
		SuccessCount: types.Int64Unknown(),
		UniqueIDs:    types.ListUnknown(types.StringType),
	}
}

func setRaw(t *testing.T, s fwschema.Schema, v any) tftypes.Value {
	t.Helper()
	p := tfsdk.Plan{Schema: s}
	if d := p.Set(context.Background(), v); d.HasError() {
		t.Fatal(d)
	}
	return p.Raw
}

func nullStateFor(s fwschema.Schema) tfsdk.State {
	return tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(context.Background()), nil)}
}

func errText(d diag.Diagnostics) string {
	var b strings.Builder
	for _, e := range d.Errors() {
		b.WriteString(e.Summary() + ": " + e.Detail() + "; ")
	}
	return b.String()
}

func TestWaitConditionSchema(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	if _, ok := s.Attributes["count"]; ok {
		t.Error("count is a Terraform meta-argument and cannot be an attribute")
	}
	hasReplace := func(name string) bool {
		a, ok := s.Attributes[name].(fwschema.StringAttribute)
		if !ok {
			return false
		}
		for _, m := range a.PlanModifiers {
			if strings.Contains(m.Description(context.Background()), "replace") ||
				strings.Contains(m.Description(context.Background()), "destroy and recreate") {
				return true
			}
		}
		return false
	}
	if !hasReplace("handle_id") {
		t.Error("handle_id must require replacement")
	}
	if _, ok := s.Attributes["handle_expires_at"]; ok {
		t.Error("the expiry comes from handle_id, so no separate attribute can bypass the check")
	}
	for _, name := range []string{"signal_count", "timeout"} {
		a := s.Attributes[name]
		var mods int
		switch v := a.(type) {
		case fwschema.Int64Attribute:
			mods = len(v.PlanModifiers)
		case fwschema.StringAttribute:
			mods = len(v.PlanModifiers)
		}
		if mods != 0 {
			t.Errorf("%s must update in place (no plan modifiers), has %d", name, mods)
		}
	}
}

func TestWaitConditionHandleSchema(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionHandleResource())
	if !s.Attributes["url"].IsSensitive() {
		t.Error("url must be sensitive")
	}
	prior := handleModel()
	prior.ID, prior.Bucket, prior.Key = types.StringValue("b/"+testKey), types.StringValue("b"), types.StringValue(testKey)
	prior.URL, prior.ExpiresAt = types.StringValue("https://x"), types.StringValue("2099-12-31T00:00:00Z")
	state := tfsdk.State{Schema: s, Raw: setRaw(t, s, &prior)}
	plan := tfsdk.Plan{Schema: s, Raw: state.Raw}
	ctx := context.Background()
	for name, change := range map[string][2]string{
		"bucket": {"b", "other"}, "key_prefix": {"Stack/Web/", "Stack/Db/"}, "generation": {"g1", "g2"},
	} {
		a, ok := s.Attributes[name].(fwschema.StringAttribute)
		if !ok {
			t.Fatalf("%s is not a string", name)
		}
		resp := &planmodifier.StringResponse{PlanValue: types.StringValue(change[1])}
		for _, m := range a.PlanModifiers {
			m.PlanModifyString(ctx, planmodifier.StringRequest{Path: path.Root(name), State: state, Plan: plan,
				StateValue: types.StringValue(change[0]), PlanValue: resp.PlanValue, ConfigValue: resp.PlanValue}, resp)
		}
		if !resp.RequiresReplace {
			t.Errorf("changing %s must replace the handle and so mint a new URL", name)
		}
	}
	exp, ok := s.Attributes["expires_in"].(fwschema.Int64Attribute)
	if !ok {
		t.Fatal("expires_in is not an int64")
	}
	iresp := &planmodifier.Int64Response{PlanValue: types.Int64Value(60)}
	for _, m := range exp.PlanModifiers {
		m.PlanModifyInt64(ctx, planmodifier.Int64Request{Path: path.Root("expires_in"), State: state, Plan: plan,
			StateValue: types.Int64Value(3600), PlanValue: iresp.PlanValue, ConfigValue: iresp.PlanValue}, iresp)
	}
	if !iresp.RequiresReplace {
		t.Error("changing expires_in must replace the handle")
	}
}

// The URL is never re-signed: Read and Update on a live handle keep it.
func TestWaitConditionHandleReadAndUpdateKeepURL(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionHandleResource())
	store := newFakeSignalStore()
	r := &WaitConditionHandleResource{engine: testSignalEngine(store, nil), providerData: &ProviderData{SignalBucket: "signals"}}
	m := handleModel()
	cresp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, cresp)
	if cresp.Diagnostics.HasError() {
		t.Fatal(errText(cresp.Diagnostics))
	}
	var created waitConditionHandleModel
	cresp.State.Get(context.Background(), &created)
	// A later clock would change the fake's URL if anything signed again.
	store.clock = func() time.Time { return time.Now().Add(time.Hour) }

	rresp := &resource.ReadResponse{State: cresp.State}
	r.Read(context.Background(), resource.ReadRequest{State: cresp.State}, rresp)
	uresp := &resource.UpdateResponse{State: cresp.State}
	r.Update(context.Background(), resource.UpdateRequest{State: cresp.State, Plan: tfsdk.Plan{Schema: s, Raw: cresp.State.Raw}}, uresp)
	for name, st := range map[string]tfsdk.State{"read": rresp.State, "update": uresp.State} {
		var got waitConditionHandleModel
		st.Get(context.Background(), &got)
		if got.URL != created.URL || got.ExpiresAt != created.ExpiresAt || got.ID != created.ID {
			t.Errorf("%s changed the handle: %+v, created %+v", name, got, created)
		}
	}
	if rresp.Diagnostics.HasError() || rresp.Diagnostics.WarningsCount() != 0 {
		t.Errorf("read diags on a live handle = %v", rresp.Diagnostics)
	}
}

// The wait reads the URL's expiry from the handle id, recorded at signing.
func TestWaitConditionExpiryComesFromHandleID(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	store := newFakeSignalStore()
	soon := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	key := "Stack/cfncompat/signals/u/until-" + soon.Format(signalKeyExpiryLayout)
	store.signal(key, "SUCCESS", "i-1", "", time.Now())
	m := waitModel(t, s)
	m.HandleID = types.StringValue("b/" + key)
	m.Timeout = types.Int64Value(3600)
	r := &WaitConditionResource{engine: testSignalEngine(store, nil)}
	resp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
	if msg := errText(resp.Diagnostics); !strings.Contains(msg, soon.Format(time.RFC3339)) || !strings.Contains(msg, "before this wait's timeout") {
		t.Fatalf("diags = %s", msg)
	}
	if store.listCalls != 0 || !resp.State.Raw.IsNull() {
		t.Errorf("polled %d times or wrote state before refusing", store.listCalls)
	}
}

func TestWaitConditionAttributeValidators(t *testing.T) {
	ctx := context.Background()
	s := resourceSchema(t, NewWaitConditionResource())
	intErr := func(attrName string, v int64) bool {
		a, ok := s.Attributes[attrName].(fwschema.Int64Attribute)
		if !ok {
			t.Fatalf("%s is not an int64", attrName)
		}
		resp := &validator.Int64Response{}
		for _, val := range a.Validators {
			val.ValidateInt64(ctx, validator.Int64Request{ConfigValue: types.Int64Value(v)}, resp)
		}
		return resp.Diagnostics.HasError()
	}
	cases := []struct {
		attr    string
		v       int64
		wantErr bool
	}{
		{"timeout", 0, true}, {"timeout", 1, false}, {"timeout", 43200, false}, {"timeout", 43201, true},
		{"signal_count", 0, true}, {"signal_count", 1, false},
	}
	for _, c := range cases {
		if got := intErr(c.attr, c.v); got != c.wantErr {
			t.Errorf("%s=%d: error = %v, want %v", c.attr, c.v, got, c.wantErr)
		}
	}
	target, ok := s.Attributes["target"].(fwschema.SingleNestedAttribute)
	if !ok {
		t.Fatal("target is not a single nested attribute")
	}
	pct, ok := target.Attributes["min_successful_instances_percent"].(fwschema.Int64Attribute)
	if !ok {
		t.Fatal("percentage is not an int64")
	}
	for v, wantErr := range map[int64]bool{-1: true, 0: false, 100: false, 101: true} {
		resp := &validator.Int64Response{}
		for _, val := range pct.Validators {
			val.ValidateInt64(ctx, validator.Int64Request{ConfigValue: types.Int64Value(v)}, resp)
		}
		if resp.Diagnostics.HasError() != wantErr {
			t.Errorf("percent %d: error = %v", v, resp.Diagnostics.HasError())
		}
	}
	str := func(v validator.String, s string) bool {
		resp := &validator.StringResponse{}
		v.ValidateString(ctx, validator.StringRequest{ConfigValue: types.StringValue(s)}, resp)
		return resp.Diagnostics.HasError()
	}
	if str(signalHandleIDValidator{}, "b/"+testKey) || !str(signalHandleIDValidator{}, "just-a-uuid") {
		t.Error("handle_id validator")
	}
	hs := resourceSchema(t, NewWaitConditionHandleResource())
	exp, ok := hs.Attributes["expires_in"].(fwschema.Int64Attribute)
	if !ok {
		t.Fatal("expires_in is not an int64")
	}
	for v, wantErr := range map[int64]bool{0: true, 1: false, 604800: false, 604801: true} {
		resp := &validator.Int64Response{}
		for _, val := range exp.Validators {
			val.ValidateInt64(ctx, validator.Int64Request{ConfigValue: types.Int64Value(v)}, resp)
		}
		if resp.Diagnostics.HasError() != wantErr {
			t.Errorf("expires_in %d: error = %v", v, resp.Diagnostics.HasError())
		}
	}
}

func TestWaitConditionValidateConfigPercentOnlyForGroups(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	for _, c := range []struct {
		typ     string
		pct     types.Int64
		wantErr bool
	}{
		{signalTargetASG, types.Int64Value(50), false},
		{signalTargetEC2Instance, types.Int64Value(50), true},
		{signalTargetEC2Instance, types.Int64Null(), false},
	} {
		m := waitModel(t, s)
		m.Target = waitTarget(t, s, c.typ, "x", c.pct)
		resp := &resource.ValidateConfigResponse{}
		(&WaitConditionResource{}).ValidateConfig(context.Background(),
			resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
		if resp.Diagnostics.HasError() != c.wantErr {
			t.Errorf("%s pct=%v: %s", c.typ, c.pct, errText(resp.Diagnostics))
		}
	}
}

func TestWaitConditionCreateSuccessWritesResults(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "i-1", "ready", time.Now())
	r := &WaitConditionResource{engine: testSignalEngine(store, nil)}
	m := waitModel(t, s)
	resp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(errText(resp.Diagnostics))
	}
	var got waitConditionModel
	resp.State.Get(context.Background(), &got)
	if got.Data.ValueString() != `{"i-1":"ready"}` || got.SuccessCount.ValueInt64() != 1 || got.ID.ValueString() != "b/"+testKey {
		t.Errorf("state = %+v", got)
	}
}

func TestWaitConditionCreateFailureWritesNoState(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	for name, setup := range map[string]func(*fakeSignalStore, *waitConditionModel){
		"failure signal": func(f *fakeSignalStore, _ *waitConditionModel) {
			f.signal(testKey, "FAILURE", "i-1", "", time.Now())
		},
		"timeout": func(*fakeSignalStore, *waitConditionModel) {},
		"url expiry": func(_ *fakeSignalStore, m *waitConditionModel) {
			m.HandleID = types.StringValue("b/Stack/cfncompat/signals/u/until-" + time.Now().UTC().Format(signalKeyExpiryLayout))
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeSignalStore()
			m := waitModel(t, s)
			setup(store, &m)
			r := &WaitConditionResource{engine: testSignalEngine(store, nil)}
			resp := &resource.CreateResponse{State: nullStateFor(s)}
			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
			if !resp.Diagnostics.HasError() {
				t.Fatal("want an error")
			}
			if !resp.State.Raw.IsNull() {
				t.Errorf("state written on failure: %v", resp.State.Raw)
			}
		})
	}
}

func TestWaitConditionUpdateIsStateOnly(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	prior := waitModel(t, s)
	prior.ID = prior.HandleID
	prior.Data = types.StringValue(`{"a":"x"}`)
	prior.SuccessCount = types.Int64Value(1)
	prior.UniqueIDs, _ = types.ListValueFrom(context.Background(), types.StringType, []string{"a"})
	planned := prior
	planned.SignalCount = types.Int64Value(5)
	planned.Timeout = types.Int64Value(3600)
	planned.Data, planned.SuccessCount, planned.UniqueIDs = types.StringUnknown(), types.Int64Unknown(), types.ListUnknown(types.StringType)

	store := newFakeSignalStore()
	r := &WaitConditionResource{engine: testSignalEngine(store, nil)}
	priorState := tfsdk.State{Schema: s, Raw: setRaw(t, s, &prior)}
	resp := &resource.UpdateResponse{State: priorState}
	r.Update(context.Background(), resource.UpdateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &planned)}, State: priorState}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(errText(resp.Diagnostics))
	}
	var got waitConditionModel
	resp.State.Get(context.Background(), &got)
	if got.SignalCount.ValueInt64() != 5 || got.Timeout.ValueInt64() != 3600 || got.Data.ValueString() != `{"a":"x"}` || got.SuccessCount.ValueInt64() != 1 {
		t.Errorf("state = %+v", got)
	}
	if store.listCalls != 0 {
		t.Errorf("Update read S3 %d times", store.listCalls)
	}
}

func TestWaitConditionTargetReplacement(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	null := types.ObjectNull(waitTargetTypes(t, s))
	inst := func(id string, pct types.Int64) types.Object {
		return waitTarget(t, s, signalTargetEC2Instance, id, pct)
	}
	grp := waitTarget(t, s, signalTargetASG, "g", types.Int64Value(50))
	grp75 := waitTarget(t, s, signalTargetASG, "g", types.Int64Value(75))
	cases := []struct {
		name         string
		prior, plan  types.Object
		wantReplaced bool
	}{
		{"same", inst("i-1", types.Int64Null()), inst("i-1", types.Int64Null()), false},
		{"new instance", inst("i-1", types.Int64Null()), inst("i-2", types.Int64Null()), true},
		{"instance unknown at plan", inst("i-1", types.Int64Null()), types.ObjectUnknown(waitTargetTypes(t, s)), true},
		{"target added", null, inst("i-1", types.Int64Null()), true},
		{"target removed", inst("i-1", types.Int64Null()), null, true},
		{"type changed", inst("g", types.Int64Null()), waitTarget(t, s, signalTargetASG, "g", types.Int64Null()), true},
		{"percentage only", grp, grp75, false},
		{"no target either side", null, null, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := &objectplanmodifier.RequiresReplaceIfFuncResponse{}
			waitTargetReplaceIf(context.Background(), planmodifier.ObjectRequest{StateValue: c.prior, PlanValue: c.plan}, resp)
			if resp.RequiresReplace != c.wantReplaced {
				t.Errorf("RequiresReplace = %v, want %v", resp.RequiresReplace, c.wantReplaced)
			}
		})
	}
}

func TestWaitConditionNeedsAWS(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionResource())
	m := waitModel(t, s)
	r := &WaitConditionResource{providerData: &ProviderData{ConfigErr: errFake("no creds")}}
	resp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
	if !strings.Contains(errText(resp.Diagnostics), "no creds") {
		t.Errorf("diags = %s", errText(resp.Diagnostics))
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

func handleModel() waitConditionHandleModel {
	return waitConditionHandleModel{
		ID: types.StringUnknown(), Bucket: types.StringUnknown(), KeyPrefix: types.StringValue("Stack/Web/"),
		Generation: types.StringValue("g1"), ExpiresIn: types.Int64Value(3600),
		Key: types.StringUnknown(), URL: types.StringUnknown(), ExpiresAt: types.StringUnknown(),
	}
}

func TestWaitConditionHandleCreateAndDelete(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionHandleResource())
	store := newFakeSignalStore()
	r := &WaitConditionHandleResource{engine: testSignalEngine(store, nil), providerData: &ProviderData{SignalBucket: "signals"}}
	m := handleModel()
	resp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(errText(resp.Diagnostics))
	}
	var got waitConditionHandleModel
	resp.State.Get(context.Background(), &got)
	if got.Bucket.ValueString() != "signals" || !strings.HasPrefix(got.ID.ValueString(), "signals/Stack/Web/cfncompat/signals/") ||
		got.URL.ValueString() == "" {
		t.Fatalf("state = %+v", got)
	}
	if _, err := time.Parse(time.RFC3339, got.ExpiresAt.ValueString()); err != nil {
		t.Errorf("expires_at = %q", got.ExpiresAt.ValueString())
	}

	store.signal(got.Key.ValueString(), "SUCCESS", "a", "", time.Now())
	store.deleteMarker(got.Key.ValueString(), time.Now())
	dresp := &resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{State: resp.State}, dresp)
	if dresp.Diagnostics.HasError() {
		t.Fatal(errText(dresp.Diagnostics))
	}
	if n := len(store.versions[got.Key.ValueString()]); n != 0 {
		t.Errorf("%d versions left after delete", n)
	}
}

func TestWaitConditionHandleCreateRefusesUnversionedBucket(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionHandleResource())
	store := newFakeSignalStore()
	store.versioning = "Suspended"
	r := &WaitConditionHandleResource{engine: testSignalEngine(store, nil), providerData: &ProviderData{}}
	m := handleModel()
	m.Bucket = types.StringValue("plain")
	resp := &resource.CreateResponse{State: nullStateFor(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: setRaw(t, s, &m)}}, resp)
	if !strings.Contains(errText(resp.Diagnostics), "versioning Suspended") || !resp.State.Raw.IsNull() {
		t.Errorf("diags = %s", errText(resp.Diagnostics))
	}
}

func TestWaitConditionHandleReadWarnsWhenExpired(t *testing.T) {
	s := resourceSchema(t, NewWaitConditionHandleResource())
	m := handleModel()
	m.ID, m.Bucket, m.Key, m.URL = types.StringValue("b/"+testKey), types.StringValue("b"), types.StringValue(testKey), types.StringValue("https://x")
	m.ExpiresAt = types.StringValue(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	st := tfsdk.State{Schema: s, Raw: setRaw(t, s, &m)}
	resp := &resource.ReadResponse{State: st}
	(&WaitConditionHandleResource{}).Read(context.Background(), resource.ReadRequest{State: st}, resp)
	if resp.Diagnostics.WarningsCount() != 1 || resp.Diagnostics.HasError() {
		t.Errorf("diags = %v", resp.Diagnostics)
	}
}
