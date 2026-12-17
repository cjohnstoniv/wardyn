// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// childRunSetFields are the fields a child run's request may set; each only narrows.
var childRunSetFields = []string{"task", "title", "description", "correlation_id", "policy_overlay", "model", "resources", "ends_after_sec"}

// childRunIntentFields are copied from the parent's kept launch setup (its launch intent), never chosen.
var childRunIntentFields = []string{"agent", "repo", "workspace_id", "workspaces", "image", "allowed_image",
	"devcontainer_repo", "devcontainer_ref", "model_provider", "integration_id", "components", "overrides",
	"task_mode", "mode_contract", "experience", "shape", "workload", "tools", "tool_approvals", "seed_auto_tools",
	"start_folder", "no_repositories_or_drives"}

// childRunRowFields are copied from the parent's run row, never chosen.
var childRunRowFields = []string{"confinement_class", "machine_kind", "gpu", "macos_base", "windows_image",
	"placement", "runner_id", "runner_pool_id", "run_in", "client", "environment"}

// childRunRefusedFields are refused when a child run's request sets them, and never copied.
var childRunRefusedFields = []string{"interactive", "desktop_window", "policy_id", "inline_policy", "drive", "drives",
	"keep_work_folder", "machine", "local_folder", "start_at", "start_time_zone", "max_wait_sec", "no_end", "service",
	"containers", "inputs", "preset", "preset_version", "wall_preset", "interactive_start", "startup"}

// copyChildIntentFields assigns exactly the childRunIntentFields fields from src to dst.
func copyChildIntentFields(dst, src *client.CreateRunRequest) {
	dst.Agent = src.Agent
	dst.Repo = src.Repo
	dst.WorkspaceID = src.WorkspaceID
	dst.Workspaces = src.Workspaces
	dst.Image = src.Image
	dst.AllowedImage = src.AllowedImage
	dst.DevcontainerRepo = src.DevcontainerRepo
	dst.DevcontainerRef = src.DevcontainerRef
	dst.ModelProvider = src.ModelProvider
	dst.IntegrationID = src.IntegrationID
	dst.Components = src.Components
	dst.Overrides = src.Overrides
	dst.TaskMode = src.TaskMode
	dst.ModeContract = src.ModeContract
	dst.Experience = src.Experience
	dst.Shape = src.Shape
	dst.Workload = src.Workload
	dst.Tools = src.Tools
	dst.ToolApprovals = src.ToolApprovals
	dst.SeedAutoTools = src.SeedAutoTools
	dst.StartFolder = src.StartFolder
	dst.NoRepositoriesOrDrives = src.NoRepositoriesOrDrives
}

// childRunRequest builds a child run's create request: the parent's launch setup from intent, the parent's
// placement from its row, and only the fields in childRunSetFields from body.
func childRunRequest(body client.CreateRunRequest, intent client.CreateRunRequest, parent types.AgentRun) client.CreateRunRequest {
	var req client.CreateRunRequest
	copyChildIntentFields(&req, &intent)
	req.ConfinementClass = string(parent.ConfinementClass)
	req.MachineKind = string(parent.MachineKind)
	req.GPU = string(parent.GPU)
	req.Placement = client.Placement(parent.Placement)
	if parent.RunnerID != nil {
		req.RunnerID = parent.RunnerID.String()
	}
	if parent.RunnerPoolID != nil {
		req.RunnerPoolID = parent.RunnerPoolID.String()
	}
	if parent.UnitID != nil {
		req.RunIn = parent.UnitID.String()
	}
	req.Client, req.Environment = parent.Client, parent.Environment
	req.Title = body.Title
	req.Description = body.Description
	req.CorrelationID = body.CorrelationID
	req.PolicyOverlay = body.PolicyOverlay
	req.Model = body.Model
	req.Resources = body.Resources
	req.EndsAfterSec = body.EndsAfterSec
	if req.Workload != nil && req.Workload.Kind == client.WorkloadAgentTask {
		// An agent task carries its own task; clone so the intent's workload is not changed.
		w := *req.Workload
		w.Task = body.Task
		req.Workload = &w
	} else {
		req.Task = body.Task
	}
	return req
}
