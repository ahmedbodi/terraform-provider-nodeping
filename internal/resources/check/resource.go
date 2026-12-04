package check

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/nodeping/terraform-provider-nodeping/internal/client"
	"github.com/nodeping/terraform-provider-nodeping/internal/datasources/checkattr"
)

var (
	_ resource.Resource                = &CheckResource{}
	_ resource.ResourceWithConfigure   = &CheckResource{}
	_ resource.ResourceWithImportState = &CheckResource{}
	_ resource.ResourceWithModifyPlan  = &CheckResource{}
)

type CheckResource struct {
	client *client.Client
}

func NewCheckResource() resource.Resource {
	return &CheckResource{}
}

func (r *CheckResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_check"
}

func (r *CheckResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = CheckSchema()
}

func (r *CheckResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T.", req.ProviderData),
		)
		return
	}

	r.client = c
}

func (r *CheckResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan CheckResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tflog.Debug(ctx, "Creating check", map[string]interface{}{
		"type":   plan.Type.ValueString(),
		"target": plan.Target.ValueString(),
	})

	createReq := r.buildCreateRequest(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	check, err := r.client.CreateCheck(ctx, createReq)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Creating Check",
			"Could not create check: "+err.Error(),
		)
		return
	}

	// Preserve the original target from plan if API normalized it (e.g., added trailing slash)
	originalTarget := plan.Target
	plannedTagsAll := plan.TagsAll
	plannedPassword := plan.Password
	expected := plan

	r.mapCheckToModel(ctx, check, &plan)
	preservePassword(&plan, plannedPassword)
	keepClearedBooleans(&plan, &expected)

	// Restore original target if it's semantically equivalent (trailing slash difference)
	if normalizeURL(originalTarget.ValueString()) == normalizeURL(plan.Target.ValueString()) {
		plan.Target = originalTarget
	}

	// tags_all is Computed, so the applied value has to match what was planned
	// even if the API echoes the list back in another order or not at all. The
	// next Read refreshes it from the API.
	if !plannedTagsAll.IsNull() && !plannedTagsAll.IsUnknown() {
		plan.TagsAll = plannedTagsAll
	}

	tflog.Debug(ctx, "Created check", map[string]interface{}{
		"id": check.ID,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *CheckResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state CheckResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tflog.Debug(ctx, "Reading check", map[string]interface{}{
		"id": state.ID.ValueString(),
	})

	check, err := r.client.GetCheck(ctx, state.ID.ValueString())
	if err != nil {
		if _, ok := err.(*client.NotFoundError); ok {
			tflog.Debug(ctx, "Check not found, removing from state", map[string]interface{}{
				"id": state.ID.ValueString(),
			})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError(
			"Error Reading Check",
			"Could not read check ID "+state.ID.ValueString()+": "+err.Error(),
		)
		return
	}

	// Preserve the original target from state if API normalized it
	originalTarget := state.Target
	statePassword := state.Password
	expected := state

	r.mapCheckToModel(ctx, check, &state)
	preservePassword(&state, statePassword)
	keepClearedBooleans(&state, &expected)

	// Restore original target if it's semantically equivalent (trailing slash difference)
	if normalizeURL(originalTarget.ValueString()) == normalizeURL(state.Target.ValueString()) {
		state.Target = originalTarget
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *CheckResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan CheckResourceModel
	var state CheckResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tflog.Debug(ctx, "Updating check", map[string]interface{}{
		"id": state.ID.ValueString(),
	})

	createReq := r.buildCreateRequest(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	// NodePing keeps whatever an update leaves out, so send the value that
	// clears each attribute the plan dropped -- see clearRemoved.
	clearRemoved(&createReq, &plan, &state)
	if public := publicForUpdate(&plan); public != nil {
		createReq.Public = public
	}

	updateReq := client.CheckUpdateRequest{CheckCreateRequest: createReq}

	// An update has to send the full lists, [] included, or NodePing keeps the
	// old ones -- see CheckUpdateRequest.
	updateReq.Notifications = createReq.Notifications
	if updateReq.Notifications == nil {
		updateReq.Notifications = []map[string]interface{}{}
	}
	// tags_all is only unknown while tags is, and then the current tags must
	// survive: a nil Tags is sent as null, which NodePing leaves alone.
	if !plan.TagsAll.IsUnknown() {
		updateReq.Tags = createReq.Tags
		if updateReq.Tags == nil {
			updateReq.Tags = []string{}
		}
	}

	check, err := r.client.UpdateCheck(ctx, state.ID.ValueString(), updateReq)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Updating Check",
			"Could not update check ID "+state.ID.ValueString()+": "+err.Error(),
		)
		return
	}

	// Preserve the original target from plan if API normalized it
	originalTarget := plan.Target
	// Preserve computed fields from plan to avoid "inconsistent result after apply" errors
	// These fields change on every API call but Terraform expects the planned values
	plannedModified := plan.Modified
	plannedContentString := plan.ContentString
	plannedTagsAll := plan.TagsAll
	plannedPassword := plan.Password
	expected := plan

	r.mapCheckToModel(ctx, check, &plan)
	preservePassword(&plan, plannedPassword)
	keepClearedBooleans(&plan, &expected)

	// Restore original target if it's semantically equivalent (trailing slash difference)
	if normalizeURL(originalTarget.ValueString()) == normalizeURL(plan.Target.ValueString()) {
		plan.Target = originalTarget
	}

	// Restore planned modified value - API always returns new timestamp but Terraform
	// expects the value from the plan (UseStateForUnknown preserves it)
	if !plannedModified.IsUnknown() {
		plan.Modified = plannedModified
	}

	// Restore planned contentstring if plan had a non-empty value but API returned empty
	// This handles the case where user explicitly set contentstring in config
	if !plannedContentString.IsNull() && plannedContentString.ValueString() != "" {
		// User explicitly set contentstring, keep their value if API returned empty
		if plan.ContentString.IsNull() || plan.ContentString.ValueString() == "" {
			plan.ContentString = plannedContentString
		}
	}

	// tags_all is Computed, so the applied value has to match what was planned
	// even if the API echoes the list back in another order or not at all. The
	// next Read refreshes it from the API.
	if !plannedTagsAll.IsNull() && !plannedTagsAll.IsUnknown() {
		plan.TagsAll = plannedTagsAll
	}

	tflog.Debug(ctx, "Updated check", map[string]interface{}{
		"id": check.ID,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *CheckResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state CheckResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tflog.Debug(ctx, "Deleting check", map[string]interface{}{
		"id": state.ID.ValueString(),
	})

	err := r.client.DeleteCheck(ctx, state.ID.ValueString())
	if err != nil {
		if _, ok := err.(*client.NotFoundError); ok {
			return
		}
		resp.Diagnostics.AddError(
			"Error Deleting Check",
			"Could not delete check ID "+state.ID.ValueString()+": "+err.Error(),
		)
		return
	}

	tflog.Debug(ctx, "Deleted check", map[string]interface{}{
		"id": state.ID.ValueString(),
	})
}

func (r *CheckResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	idParts := strings.Split(req.ID, ":")

	var checkID string
	var customerID string

	if len(idParts) == 2 {
		customerID = idParts[0]
		checkID = idParts[1]
	} else if len(idParts) == 1 {
		checkID = idParts[0]
	} else {
		resp.Diagnostics.AddError(
			"Invalid Import ID",
			fmt.Sprintf("Expected import ID in format 'check_id' or 'customer_id:check_id', got: %s", req.ID),
		)
		return
	}

	tflog.Debug(ctx, "Importing check", map[string]interface{}{
		"check_id":    checkID,
		"customer_id": customerID,
	})

	c := r.client
	if customerID != "" {
		c = c.WithCustomerID(customerID)
	}

	check, err := c.GetCheck(ctx, checkID)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Importing Check",
			"Could not import check: "+err.Error(),
		)
		return
	}

	var state CheckResourceModel
	r.mapCheckToModel(ctx, check, &state)

	// mapCheckToModel only fills tags_all, because on a refresh tags belongs to
	// the configuration. An import has no configuration to read, so reconstruct
	// tags as the half of tags_all that is not a provider default -- that is
	// what the configuration would have to say to produce this check.
	resp.Diagnostics.Append(setImportedTags(ctx, &state, c.GetDefaultTags())...)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// setImportedTags derives tags from an imported check's tags_all by removing
// the provider's default tags. A check carrying nothing but defaults gets a
// null tags, matching a configuration that omits the argument entirely.
func setImportedTags(ctx context.Context, state *CheckResourceModel, defaultTags []string) diag.Diagnostics {
	var diags diag.Diagnostics

	if state.TagsAll.IsNull() || state.TagsAll.IsUnknown() {
		state.Tags = types.ListNull(types.StringType)
		return diags
	}

	var all []string
	diags.Append(state.TagsAll.ElementsAs(ctx, &all, false)...)
	if diags.HasError() {
		return diags
	}

	isDefault := make(map[string]bool, len(defaultTags))
	for _, tag := range defaultTags {
		isDefault[tag] = true
	}

	own := make([]string, 0, len(all))
	for _, tag := range all {
		if !isDefault[tag] {
			own = append(own, tag)
		}
	}

	if len(own) == 0 {
		state.Tags = types.ListNull(types.StringType)
		return diags
	}

	tags, d := types.ListValueFrom(ctx, types.StringType, own)
	diags.Append(d...)
	state.Tags = tags

	return diags
}

func (r *CheckResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// Skip if destroying or client not configured
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}

	var plan CheckResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// tags is the configuration's own value and must be left exactly as it is:
	// it is Optional, so Terraform rejects a plan that changes it. The merge
	// with default_tags lands in tags_all instead.
	//
	// tags_all stays unknown while tags is, so an unknown tag list does not get
	// silently flattened into the defaults alone.
	if plan.Tags.IsUnknown() {
		plan.TagsAll = types.ListUnknown(types.StringType)
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	var configuredTags []string
	if !plan.Tags.IsNull() {
		resp.Diagnostics.Append(plan.Tags.ElementsAs(ctx, &configuredTags, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	tagsAll, diags := types.ListValueFrom(ctx, types.StringType, mergeTags(r.client.GetDefaultTags(), configuredTags))
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.TagsAll = tagsAll
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

// mergeTags returns the provider's default tags followed by the check's own,
// with duplicates removed and order preserved. The result is always non-nil so
// that a check with no tags at all plans to an empty list rather than null --
// tags_all is Computed and may not stay unknown after apply.
func mergeTags(defaultTags, configuredTags []string) []string {
	merged := make([]string, 0, len(defaultTags)+len(configuredTags))
	seen := make(map[string]bool, len(defaultTags)+len(configuredTags))

	for _, tag := range append(append([]string{}, defaultTags...), configuredTags...) {
		if seen[tag] {
			continue
		}
		seen[tag] = true
		merged = append(merged, tag)
	}

	return merged
}

func (r *CheckResource) buildCreateRequest(ctx context.Context, plan *CheckResourceModel, diags *diag.Diagnostics) client.CheckCreateRequest {
	req := client.CheckCreateRequest{
		Type:   plan.Type.ValueString(),
		Target: plan.Target.ValueString(),
	}

	// Optional+Computed attributes are unknown during plan when the user does
	// not set them. Sending the zero value would overwrite whatever the API
	// would otherwise pick, so skip them entirely.
	if !plan.Label.IsNull() && !plan.Label.IsUnknown() {
		req.Label = plan.Label.ValueString()
	}

	if !plan.Enabled.IsNull() {
		if plan.Enabled.ValueBool() {
			req.Enabled = "active"
		} else {
			req.Enabled = "false"
		}
	}

	if !plan.Public.IsNull() {
		req.Public = plan.Public.ValueBool()
	}

	if !plan.Interval.IsNull() {
		req.Interval = plan.Interval.ValueFloat64()
	}

	if !plan.Threshold.IsNull() {
		req.Threshold = int(plan.Threshold.ValueInt64())
	}

	if !plan.Sens.IsNull() {
		req.Sens = int(plan.Sens.ValueInt64())
	}

	if !plan.Mute.IsNull() {
		req.Mute = plan.Mute.ValueBool()
	}

	if !plan.Dep.IsNull() {
		req.Dep = plan.Dep.ValueString()
	}

	if !plan.Description.IsNull() {
		req.Description = plan.Description.ValueString()
	}

	if !plan.AutoDiag.IsNull() {
		req.AutoDiag = plan.AutoDiag.ValueBool()
	}

	if !plan.RunLocations.IsNull() && !plan.RunLocations.IsUnknown() {
		var locations []string
		diags.Append(plan.RunLocations.ElementsAs(ctx, &locations, false)...)
		if len(locations) > 0 {
			req.RunLocations = locations
		}
	}

	if !plan.HomeLoc.IsNull() {
		req.HomeLoc = plan.HomeLoc.ValueString()
	}

	// tags_all, not tags: it is what ModifyPlan merged with the provider's
	// default_tags, and so what the check should actually carry. It is only
	// unknown when tags itself is.
	if !plan.TagsAll.IsNull() && !plan.TagsAll.IsUnknown() {
		var tags []string
		diags.Append(plan.TagsAll.ElementsAs(ctx, &tags, false)...)
		req.Tags = tags
	}

	if !plan.ContentString.IsNull() {
		req.ContentString = stringPtr(plan.ContentString.ValueString())
	}

	if !plan.Regex.IsNull() {
		req.Regex = plan.Regex.ValueBool()
	}

	if !plan.Invert.IsNull() {
		req.Invert = plan.Invert.ValueBool()
	}

	if !plan.Follow.IsNull() {
		req.Follow = plan.Follow.ValueBool()
	}

	if !plan.Method.IsNull() {
		req.Method = stringPtr(plan.Method.ValueString())
	}

	if !plan.StatusCode.IsNull() {
		req.StatusCode = int(plan.StatusCode.ValueInt64())
	}

	if !plan.SendHeaders.IsNull() && !plan.SendHeaders.IsUnknown() {
		req.SendHeaders = headersToAPI(ctx, plan.SendHeaders, diags)
	}

	if !plan.ReceiveHeaders.IsNull() && !plan.ReceiveHeaders.IsUnknown() {
		req.ReceiveHeaders = headersToAPI(ctx, plan.ReceiveHeaders, diags)
	}

	if !plan.PostData.IsNull() {
		req.PostData = stringPtr(plan.PostData.ValueString())
	}

	if !plan.Port.IsNull() {
		req.Port = int(plan.Port.ValueInt64())
	}

	if !plan.Username.IsNull() {
		req.Username = plan.Username.ValueString()
	}

	if !plan.Password.IsNull() {
		req.Password = plan.Password.ValueString()
	}

	if !plan.Secure.IsNull() {
		req.Secure = plan.Secure.ValueString()
	}

	if !plan.Verify.IsNull() {
		req.Verify = plan.Verify.ValueBool()
	}

	if !plan.IPv6.IsNull() {
		req.IPv6 = plan.IPv6.ValueBool()
	}

	if !plan.DNSType.IsNull() {
		req.DNSType = plan.DNSType.ValueString()
	}

	if !plan.DNSToResolve.IsNull() {
		req.DNSToResolve = plan.DNSToResolve.ValueString()
	}

	if !plan.DNSSection.IsNull() {
		req.DNSSection = plan.DNSSection.ValueString()
	}

	if !plan.DNSRD.IsNull() {
		req.DNSRD = plan.DNSRD.ValueBool()
	}

	if !plan.Transport.IsNull() {
		req.Transport = plan.Transport.ValueString()
	}

	if !plan.WarningDays.IsNull() {
		req.WarningDays = int(plan.WarningDays.ValueInt64())
	}

	if !plan.ServerName.IsNull() {
		req.ServerName = stringPtr(plan.ServerName.ValueString())
	}

	if !plan.Email.IsNull() {
		req.Email = plan.Email.ValueString()
	}

	if !plan.Database.IsNull() {
		req.Database = plan.Database.ValueString()
	}

	if !plan.Query.IsNull() {
		req.Query = plan.Query.ValueString()
	}

	if !plan.Namespace.IsNull() {
		req.Namespace = plan.Namespace.ValueString()
	}

	if !plan.SSHKey.IsNull() {
		req.SSHKey = plan.SSHKey.ValueString()
	}

	if !plan.ClientCert.IsNull() {
		req.ClientCert = plan.ClientCert.ValueString()
	}

	if !plan.SNMPv.IsNull() {
		req.SNMPv = plan.SNMPv.ValueString()
	}

	if !plan.SNMPCom.IsNull() {
		req.SNMPCom = plan.SNMPCom.ValueString()
	}

	if !plan.VerifyVolume.IsNull() {
		req.VerifyVolume = plan.VerifyVolume.ValueBool()
	}

	if !plan.VolumeMin.IsNull() {
		req.VolumeMin = int(plan.VolumeMin.ValueInt64())
	}

	if len(plan.Notifications) > 0 {
		for _, n := range plan.Notifications {
			notif := map[string]interface{}{
				n.ContactID.ValueString(): map[string]interface{}{
					"delay":    int(n.Delay.ValueInt64()),
					"schedule": n.Schedule.ValueString(),
				},
			}
			req.Notifications = append(req.Notifications, notif)
		}
	}

	return req
}

func (r *CheckResource) mapCheckToModel(ctx context.Context, check *client.Check, model *CheckResourceModel) {
	model.ID = types.StringValue(check.ID)
	model.CustomerID = types.StringValue(check.CustomerID)
	model.Type = types.StringValue(check.Type)
	model.Label = types.StringValue(check.Label)

	if check.Enabled == "active" || check.Enabled == "true" {
		model.Enabled = types.BoolValue(true)
	} else {
		model.Enabled = types.BoolValue(false)
	}

	model.Public = types.BoolValue(check.Public)
	model.AutoDiag = types.BoolValue(check.AutoDiag)

	if interval, err := check.Interval.Float64(); err == nil {
		model.Interval = types.Float64Value(interval)
	}

	model.State = types.Int64Value(int64(check.State))
	model.Created = types.Int64Value(check.Created)
	model.Modified = types.Int64Value(check.Modified)

	model.Description = checkattr.OptionalDescription(check.Description)

	// Only tags_all is refreshed from the API. tags is the configuration's own
	// value: overwriting it with the API's list would fold default_tags into it
	// and produce a permanent diff against the configuration.
	if check.Tags != nil {
		tagsAll, _ := types.ListValueFrom(ctx, types.StringType, check.Tags)
		model.TagsAll = tagsAll
	} else {
		model.TagsAll = types.ListValueMust(types.StringType, []attr.Value{})
	}

	// Handle RunLocations - API returns false when not set, or []string when set
	switch rl := check.RunLocations.(type) {
	case []interface{}:
		locations := make([]string, 0, len(rl))
		for _, loc := range rl {
			if s, ok := loc.(string); ok {
				locations = append(locations, s)
			}
		}
		if len(locations) > 0 {
			runLocs, _ := types.ListValueFrom(ctx, types.StringType, locations)
			model.RunLocations = runLocs
		} else {
			model.RunLocations = types.ListNull(types.StringType)
		}
	case []string:
		if len(rl) > 0 {
			runLocs, _ := types.ListValueFrom(ctx, types.StringType, rl)
			model.RunLocations = runLocs
		} else {
			model.RunLocations = types.ListNull(types.StringType)
		}
	default:
		model.RunLocations = types.ListNull(types.StringType)
	}

	model.Target = types.StringValue(check.Parameters.Target)

	if threshold, ok := check.Parameters.Threshold.(float64); ok {
		model.Threshold = types.Int64Value(int64(threshold))
	} else if threshold, ok := check.Parameters.Threshold.(string); ok {
		var t int
		fmt.Sscanf(threshold, "%d", &t)
		model.Threshold = types.Int64Value(int64(t))
	}

	if sens, ok := check.Parameters.Sens.(float64); ok {
		model.Sens = types.Int64Value(int64(sens))
	} else if sens, ok := check.Parameters.Sens.(string); ok {
		var s int
		fmt.Sscanf(sens, "%d", &s)
		model.Sens = types.Int64Value(int64(s))
	}

	// ContentString: only set if API returns non-empty value
	// Empty string from API should be treated as null to match TF config expectations
	if check.Parameters.ContentString != "" {
		model.ContentString = types.StringValue(check.Parameters.ContentString)
	} else {
		model.ContentString = types.StringNull()
	}

	// Map boolean fields from API - only set if API returns a value
	// These fields are check-type specific and may not be returned by the API
	model.Regex = readOptionalBool(check.Parameters.Regex, model.Regex)
	model.Invert = readOptionalBool(check.Parameters.Invert, model.Invert)
	model.Follow = readOptionalBool(check.Parameters.Follow, model.Follow)
	model.IPv6 = readOptionalBool(check.Parameters.IPv6, model.IPv6)
	model.Verify = readOptionalBool(check.Parameters.Verify, model.Verify)
	model.DNSRD = readOptionalBool(check.Parameters.DNSRD, model.DNSRD)
	// Mute is a top-level field that the API always returns
	model.Mute = types.BoolValue(parseBoolInterface(check.Mute))

	// Dep is a top-level field for notification dependency
	if dep, ok := check.Dep.(string); ok && dep != "" {
		model.Dep = types.StringValue(dep)
	} else {
		model.Dep = types.StringNull()
	}

	// Map statuscode from API - only set if API returns a value
	if check.Parameters.StatusCode != nil {
		if statusCode, ok := check.Parameters.StatusCode.(float64); ok {
			model.StatusCode = types.Int64Value(int64(statusCode))
		} else if statusCode, ok := check.Parameters.StatusCode.(string); ok {
			var sc int
			fmt.Sscanf(statusCode, "%d", &sc)
			if sc > 0 {
				model.StatusCode = types.Int64Value(int64(sc))
			}
		}
	}

	if check.Parameters.Method != "" {
		model.Method = types.StringValue(check.Parameters.Method)
	} else {
		model.Method = types.StringNull()
	}

	if check.Parameters.DNSType != "" {
		model.DNSType = types.StringValue(check.Parameters.DNSType)
	} else {
		model.DNSType = types.StringNull()
	}

	if check.Parameters.DNSToResolve != "" {
		model.DNSToResolve = types.StringValue(check.Parameters.DNSToResolve)
	} else {
		model.DNSToResolve = types.StringNull()
	}

	if check.Parameters.ServerName != "" {
		model.ServerName = types.StringValue(check.Parameters.ServerName)
	} else {
		model.ServerName = types.StringNull()
	}

	if check.Parameters.VerifyVolume != nil {
		model.VerifyVolume = types.BoolValue(parseBoolInterface(check.Parameters.VerifyVolume))
	} else {
		model.VerifyVolume = types.BoolNull()
	}

	if volumeMin, ok := check.Parameters.VolumeMin.(float64); ok {
		model.VolumeMin = types.Int64Value(int64(volumeMin))
	} else {
		model.VolumeMin = types.Int64Null()
	}

	model.WarningDays = warningDaysFromAPI(check.Parameters.WarningDays)

	if port, ok := check.Parameters.Port.(float64); ok {
		model.Port = types.Int64Value(int64(port))
	} else {
		model.Port = types.Int64Null()
	}

	// NodePing doesn't always return the username, so keep the known value
	// rather than nulling it, which breaks every apply.
	if check.Parameters.Username != "" {
		model.Username = types.StringValue(check.Parameters.Username)
	}

	// The API never returns the password, so there is nothing to map. Callers
	// must restore the configured value; see preservePassword.
	model.Password = types.StringNull()

	if len(check.Parameters.SendHeaders) > 0 {
		headers, _ := types.MapValueFrom(ctx, types.StringType, check.Parameters.SendHeaders)
		model.SendHeaders = headers
	} else {
		model.SendHeaders = types.MapNull(types.StringType)
	}

	if len(check.Parameters.ReceiveHeaders) > 0 {
		headers, _ := types.MapValueFrom(ctx, types.StringType, check.Parameters.ReceiveHeaders)
		model.ReceiveHeaders = headers
	} else {
		model.ReceiveHeaders = types.MapNull(types.StringType)
	}

	// SSHKey and ClientCert can be string or bool from API
	if sshKey, ok := check.Parameters.SSHKey.(string); ok && sshKey != "" {
		model.SSHKey = types.StringValue(sshKey)
	} else {
		model.SSHKey = types.StringNull()
	}

	if clientCert, ok := check.Parameters.ClientCert.(string); ok && clientCert != "" {
		model.ClientCert = types.StringValue(clientCert)
	} else {
		model.ClientCert = types.StringNull()
	}

	previousNotifications := model.Notifications
	if len(check.Notifications) > 0 {
		model.Notifications = make([]NotificationModel, 0, len(check.Notifications))
		// Track seen notifications to avoid duplicates
		seen := make(map[string]bool)
		for i, n := range check.Notifications {
			for contactID, config := range n {
				if configMap, ok := config.(map[string]interface{}); ok {
					var delay int64
					if d, ok := configMap["delay"].(float64); ok {
						delay = int64(d)
					}
					schedule := "All"
					if s, ok := configMap["schedule"].(string); ok {
						schedule = s
					}

					// NodePing echoes back a contact group's name rather than its ID
					// in the notifications map key. Fall back to the previously known
					// contact_id at the same position to avoid a spurious diff/crash.
					if !isNodePingID(contactID) && i < len(previousNotifications) {
						contactID = previousNotifications[i].ContactID.ValueString()
					}

					// Create unique key for deduplication
					key := fmt.Sprintf("%s:%d:%s", contactID, delay, schedule)
					if seen[key] {
						continue // Skip duplicate
					}
					seen[key] = true

					notif := NotificationModel{
						ContactID: types.StringValue(contactID),
						Delay:     types.Int64Value(delay),
						Schedule:  types.StringValue(schedule),
					}
					model.Notifications = append(model.Notifications, notif)
				}
			}
		}
	} else {
		model.Notifications = nil
	}
}

// preservePassword restores a write-only credential after mapCheckToModel.
// NodePing does not echo the password back, so mapping the response would
// replace the configured value with null and fail the apply with
// "inconsistent values for sensitive attribute".
func preservePassword(model *CheckResourceModel, configured types.String) {
	if !configured.IsNull() && !configured.IsUnknown() {
		model.Password = configured
	}
}

// warningDaysFromAPI maps the API's warningdays onto the model. A check that
// should fail only once its certificate expires has no warning period, and the
// API reports that in three ways: "" or no field at all for checks written
// through the API, and 0 for any check saved in the web interface with the
// field left empty. All three read as null. Reading 0 as a number would put a
// value in state that the schema's AtLeast(1) validator rejects in
// configuration, so such a check could be neither imported nor planned
// without a permanent diff.
func warningDaysFromAPI(v interface{}) types.Int64 {
	if days, ok := v.(float64); ok && days > 0 {
		return types.Int64Value(int64(days))
	}
	return types.Int64Null()
}

// isNodePingID reports whether s looks like a NodePing object ID (which always
// starts with a numeric timestamp prefix), as opposed to a human-readable name.
func isNodePingID(s string) bool {
	return len(s) > 0 && s[0] >= '0' && s[0] <= '9'
}

func normalizeURL(u string) string {
	return strings.TrimSuffix(u, "/")
}

// parseBoolInterface converts various interface{} types to bool.
// NodePing API returns booleans as bool, string ("true"/"false"), or numbers (0/1).
// readOptionalBool maps an optional boolean from the API onto the model.
// The API reports false for options that were never set, so false keeps an
// unset value unset instead of producing an inconsistent result after apply.
// e.g. config omits invert, API returns "invert": false -> invert stays null.
func readOptionalBool(api interface{}, prior types.Bool) types.Bool {
	if api == nil {
		return prior
	}

	value := parseBoolInterface(api)
	if !value && prior.IsNull() {
		return prior
	}

	return types.BoolValue(value)
}

func parseBoolInterface(v interface{}) bool {
	if v == nil {
		return false
	}
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return val == "true" || val == "1"
	case float64:
		return val != 0
	case int:
		return val != 0
	default:
		return false
	}
}
