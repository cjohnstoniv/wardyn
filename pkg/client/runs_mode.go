// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The 0.9 run-mode contract: what a person is starting. A new client sends
// `experience` plus the carriers below; an older client keeps sending today's
// `agent`, `task`, `task_mode`, `interactive` and `interactive_start`, and the
// server reads those as before. A request never mixes the two (the server
// refuses it with run_mode_conflict), and a new client's unset mode is never
// inferred (run_mode_required).
//
// The legacy fields stay the engine's input in this release: the server
// projects the carriers onto them once, at decode, so one policy engine decides
// the run. What the engine cannot honour yet is refused with
// request_field_unavailable, never dropped (internal/api/run_mode.go).

// Experience is the canonical run mode.
type Experience = types.RunExperience

// The two experiences. Background is a task or a command with no interactive
// surface; Interactive is general sandboxed work through whatever surfaces the
// placement supports.
const (
	ExperienceBackground  = types.ExperienceBackground
	ExperienceInteractive = types.ExperienceInteractive
)

// WorkloadKind says what a background run executes.
type WorkloadKind string

const (
	// WorkloadAgentTask runs one harness on a task.
	WorkloadAgentTask WorkloadKind = "agent_task"
	// WorkloadCommand runs a plain shell command in the governed sandbox: no
	// harness and no model credential.
	WorkloadCommand WorkloadKind = "command"
	// WorkloadAdopted runs a pod your platform creates in a namespace Wardyn
	// governs. Wardyn holds the pod, checks it against this run and releases it.
	WorkloadAdopted WorkloadKind = "adopted"
)

// RunWorkload is what a Background run does. Exactly one of the three shapes:
// agent_task carries Agent and Task, command carries Command, adopted carries
// Namespace and Containers. Autonomous execution follows from the mode, so
// there is no separate autonomy choice.
//
// Since 0.12 RunWorkload holds a slice (Containers), so it is not comparable:
// code that compared two values with == or used one as a map key no longer
// compiles. Compare the fields you need, or use reflect.DeepEqual.
type RunWorkload struct {
	Kind WorkloadKind `json:"kind"`
	// Agent is the harness an agent task runs (claude-code, codex-cli, a custom
	// agent): the id of the one included tool it runs.
	Agent string `json:"agent,omitempty"`
	// Task is the harness's prompt.
	Task string `json:"task,omitempty"`
	// Command is the shell command a command workload runs, as task_mode "exec"
	// runs a task today.
	Command string `json:"command,omitempty"`
	// Namespace is the governed namespace an adopted run's pod is created in.
	Namespace string `json:"namespace,omitempty"`
	// Containers are the containers of an adopted run's pod, 1 to 16: each is
	// named, pinned to an image digest and given the CPU and memory the pod
	// requests for it.
	Containers []AdoptedContainer `json:"containers,omitempty"`
}

// AdoptedContainer is one container of the pod an adopted run releases.
type AdoptedContainer struct {
	Name      string `json:"name"`
	Image     string `json:"image"`
	CPUMillis int    `json:"cpu_millis"`
	MemoryMiB int    `json:"memory_mib"`
}

// RunAdoption is the adopted-run view of GET /runs/{id} and of the create
// answer: where the run's pod stands and what the pod must carry.
type RunAdoption struct {
	Namespace string `json:"namespace"`
	// State is waiting (no pod bound yet), bound (a pod was released) or refused.
	State string `json:"state"`
	// Pod is the name of the bound pod.
	Pod string `json:"pod,omitempty"`
	// Refusal is why a pod was refused.
	Refusal         string                   `json:"refusal,omitempty"`
	PodRequirements *AdoptionPodRequirements `json:"pod_requirements,omitempty"`
}

// AdoptionPodRequirements is what the platform's controller writes into the
// pod. Wardyn writes none of it.
type AdoptionPodRequirements struct {
	SchedulingGate   string             `json:"scheduling_gate"`
	Labels           map[string]string  `json:"labels"`
	TicketAnnotation string             `json:"ticket_annotation"`
	RuntimeClassName string             `json:"runtime_class_name,omitempty"`
	EnvConfigMap     string             `json:"env_config_map"`
	CAConfigMap      string             `json:"ca_config_map"`
	Containers       []AdoptedContainer `json:"containers"`
}

// IncludedToolKind says what an included tool is.
type IncludedToolKind string

const (
	// IncludedToolHarness is an agent harness; its ID is its agent name.
	IncludedToolHarness IncludedToolKind = "harness"
	// IncludedToolComponent is a component with a bounded configuration.
	IncludedToolComponent IncludedToolKind = "component"
)

// IncludedTool is one tool instance the run includes. Including a tool is not
// starting it and grants it no credential: each tool carries its own model
// provider or configuration, its own tool rules and its own default effect, so
// independent tools never share one selection.
type IncludedTool struct {
	// ID names the instance, once per request. For a harness it is the agent
	// name; it is the key Startup.Tool, the approval broker and the per-harness
	// rules all use.
	ID   string           `json:"id"`
	Kind IncludedToolKind `json:"kind"`
	// ModelProvider is a harness's model provider (GET /model-providers, by id).
	// Empty takes the same defaults a run's model_provider does.
	ModelProvider string `json:"model_provider,omitempty"`
	// Component is a component tool's reference and its bounded configuration.
	Component *ComponentRef `json:"component,omitempty"`
	// ToolRules are this harness's tool rules, in the language of a policy's
	// tool_rules, and DefaultEffect its own "*" effect. The approval broker
	// evaluates the rules of the harness that raised the call.
	ToolRules     []types.ToolRule `json:"tool_rules,omitempty"`
	DefaultEffect types.ToolEffect `json:"default_effect,omitempty"`
	// Task is this harness's own prompt in a background agent task that runs
	// several agents side by side (WARDYN_MULTI_AGENT_TASKS): every included
	// harness but workload.agent, whose prompt is workload.task, carries one.
	// The sandbox then holds every agent's rules met (strictest wins), and the
	// run ends when the last agent exits, failed if any failed.
	Task string `json:"task,omitempty"`
}

// StartupKind is the one discriminator of what starts automatically.
type StartupKind string

const (
	StartupNone    StartupKind = "none"
	StartupHarness StartupKind = "harness"
	StartupCommand StartupKind = "command"
)

// RunStartup is what an Interactive run starts on its own: nothing, one included
// harness, or one command. It is one choice, never two competing launches, and
// removing the startup harness clears it; the server never substitutes another.
// Absent is the same as none.
type RunStartup struct {
	Kind StartupKind `json:"kind"`
	// Tool is the included tool a harness startup launches.
	Tool string `json:"tool,omitempty"`
	// Command is the startup command a command startup runs once at boot.
	Command string `json:"command,omitempty"`
	// Prompt is the starting prompt a harness startup opens with: the startup
	// harness's first message. A harness startup only; it is task text, held to
	// the same scans and limits as a task.
	Prompt string `json:"prompt,omitempty"`
}

// StartFolderKind says where the run's one working directory comes from.
type StartFolderKind string

const (
	// StartFolderImageDefault is the image's own working directory.
	StartFolderImageDefault StartFolderKind = "image_default"
	// StartFolderAttachment is a folder inside one attached workspace or drive.
	StartFolderAttachment StartFolderKind = "attachment"
)

// StartFolder is the run's one starting folder: the initial working directory of
// every start (a background command or task, an interactive terminal, a
// harness). Every other mount stays available without becoming a second one.
type StartFolder struct {
	Kind StartFolderKind `json:"kind"`
	// Attachment is the workspace id of one of the request's attachments, or
	// StartFolderDrive for the person's drive. An attachment kind names exactly
	// one of Attachment and DriveID.
	Attachment string `json:"attachment,omitempty"`
	// Repo, with a workspace Attachment, names one of the repositories the run
	// clones from it: the folder is that clone. Without it the folder is the
	// workspace's first attachment.
	Repo string `json:"repo,omitempty"`
	// DriveID names one drive of the run's drive list. Refused with
	// request_field_unavailable until the server attaches several drives.
	DriveID string `json:"drive_id,omitempty"`
	// Subpath is a relative path inside the attachment's mount: no "..", no
	// leading "/". Empty is the mount's root.
	Subpath string `json:"subpath,omitempty"`
}

// StartFolderDrive names the person's drive as a start folder attachment.
const StartFolderDrive = "drive"

// RunShape is the New Run choice a run was set up from.
type RunShape = types.RunShape

// The run shapes.
const (
	RunShapeAgentTask   = types.RunShapeAgentTask
	RunShapeEnvironment = types.RunShapeEnvironment
	RunShapeApplication = types.RunShapeApplication
)

// RunModeContractV09 is the one value of CreateRunRequest.ModeContract.
const RunModeContractV09 = "0.9"

// UsesRunMode reports whether the request is a new client's: it carries the
// contract marker or any of the run-mode contract's fields, so its mode must be
// explicit. The marker is what lets the server refuse "nothing chosen" instead of
// reading a client that sent no carrier as an older one.
func (r CreateRunRequest) UsesRunMode() bool {
	return r.ModeContract != "" || r.Experience != "" || r.Workload != nil || len(r.Tools) > 0 || r.Startup != nil || r.StartFolder != nil || r.NoRepositoriesOrDrives
}

// EffectiveExperience is the documented compatibility mapping from an older
// client's fields: a request is Interactive when it says so or has no task (the
// server coerces such a request to idle and attachable), and Background
// otherwise. A request that carries `experience` is its own answer. The mapping
// is for reading old requests (display, documentation); the server stores an
// experience only for a request that carried one, so an older client's run keeps
// every door's behaviour. Never use it to admit a run: admission reads the
// stored value (types.RunnerPoolLimits.AllowsRunType).
func (r CreateRunRequest) EffectiveExperience() Experience {
	switch {
	case r.Experience != "":
		return r.Experience
	case r.Interactive || strings.TrimSpace(r.Task) == "":
		return ExperienceInteractive
	}
	return ExperienceBackground
}
