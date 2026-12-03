// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// agentConfigSite is a site config whose user-drive provider has the agent_config switch as given and team drives on.
func agentConfigSite(noAgentConfig bool) types.SiteConfig {
	return types.SiteConfig{WorkspaceProviders: &types.WorkspaceProviders{Storage: &types.StorageProviders{
		UserDrive: &types.UserDriveProvider{TeamDrives: true, NoAgentConfig: noAgentConfig}}}}
}

// agentConfigSiteErrStore is a multiDriveStore whose site config cannot be read.
type agentConfigSiteErrStore struct{ *multiDriveStore }

func (agentConfigSiteErrStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, errors.New("site config unreadable")
}

func agentConfigReq(ctx context.Context) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(ctx)
}

func flaggedDrive() []runDrive { return []runDrive{{target: runner.DriveTarget, agentConfig: true}} }

// The flag rides drives[] and the legacy drive to the run's env value and to the attachments, on exactly the drives
// that asked.
func TestAgentConfig_FlagRidesTheDrive(t *testing.T) {
	ds := newDriveSet()
	srv, _ := multiDriveServer(ds.personal, ds.team, ds.share)
	req := drivesRequest(ds.team.Drive.ID.String(), ds.personal.Drive.ID.String(), ds.share.Drive.ID.String())
	req.Drives[0].AgentConfig, req.Drives[1].AgentConfig = true, true
	drives, ref := authorizeDrives(srv, driveMemberCtx([]string{"eng"}, false), req)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if got, want := agentConfigDirs(drives), runner.DrivesRoot+"/team-data,"+runner.DriveTarget; got != want {
		t.Errorf("agentConfigDirs = %q, want %q", got, want)
	}
	var flagged []string
	for _, a := range runAttachmentFacts(driveTargets(drives), -1, false) {
		if a.AgentConfig {
			flagged = append(flagged, a.DriveID)
		}
	}
	if want := []string{ds.team.Drive.ID.String(), ds.personal.Drive.ID.String()}; !slices.Equal(flagged, want) {
		t.Errorf("attachments with agent_config = %v, want %v", flagged, want)
	}

	legacy, lst := multiDriveServer(ds.personal)
	lst.driveStore.drive, lst.driveStore.grant, lst.driveStore.tier = &ds.personal.Drive, &ds.personal.Grant, types.CapabilitySubjectUser
	drives, ref = legacy.authorizeRequestDrives(agentConfigReq(driveMemberCtx(nil, false)),
		createRunRequest{Agent: "claude-code", Task: "t", Drive: &client.DriveSelection{Enabled: true, AgentConfig: true}}, governanceCeiling{})
	if ref != nil || len(drives) != 1 {
		t.Fatalf("legacy drive: drives %v, refusal %+v, want one drive", drives, ref)
	}
	if got := agentConfigDirs(drives); got != runner.DriveTarget {
		t.Errorf("legacy agentConfigDirs = %q, want %q", got, runner.DriveTarget)
	}
}

// Nothing about the caller decides it: a person, a portal and a service all get no refusal while the switch allows.
func TestAgentConfig_NoCallerCheck(t *testing.T) {
	srv, _ := multiDriveServer()
	for name, ctx := range map[string]context.Context{
		"member":  driveMemberCtx([]string{"eng"}, false),
		"portal":  viaPortal(driveMemberCtx([]string{"eng"}, false), uuid.New()),
		"service": withServiceIdentity(context.Background(), "svc", "sponsor@corp.example"),
		"nobody":  context.Background(),
	} {
		if ref := srv.agentConfigRefusal(agentConfigReq(ctx), flaggedDrive()); ref != nil {
			t.Errorf("%s: refusal %+v, want none", name, ref)
		}
	}
}

func TestAgentConfig_SwitchRefuses(t *testing.T) {
	srv, st := multiDriveServer()
	st.site = agentConfigSite(true)
	ref := srv.agentConfigRefusal(agentConfigReq(driveMemberCtx(nil, false)), flaggedDrive())
	if ref == nil || ref.status != http.StatusUnprocessableEntity || ref.body.Reason != reasonDriveAgentConfigOff || ref.body.Error != driveAgentConfigOffMsg {
		t.Fatalf("switch on: %+v, want 422 %s %q", ref, reasonDriveAgentConfigOff, driveAgentConfigOffMsg)
	}
	if ref.decision != nil {
		t.Errorf("switch on: authz decision %+v, want none (an org switch, like drives_disabled)", ref.decision)
	}
	st.site = agentConfigSite(false)
	if ref := srv.agentConfigRefusal(agentConfigReq(driveMemberCtx(nil, false)), flaggedDrive()); ref != nil {
		t.Errorf("switch off: %+v, want none", ref)
	}
}

// The portal's uniform denial is unchanged by the flag, and the switch answers only for a drive the portal may attach.
func TestAgentConfig_PortalOrder(t *testing.T) {
	f := newPortalDriveFixture(t)
	ctx := viaPortal(driveMemberCtx([]string{"eng"}, false), f.one)
	for _, on := range []bool{false, true} {
		f.st.site = agentConfigSite(on)
		plain := drivesRequest(f.otherPortal.Drive.ID.String())
		asked := drivesRequest(f.otherPortal.Drive.ID.String())
		asked.Drives[0].AgentConfig = true
		wantDrives, want := authorizeDrives(f.srv, ctx, plain)
		gotDrives, got := authorizeDrives(f.srv, ctx, asked)
		if want == nil || got == nil || len(wantDrives) != 0 || len(gotDrives) != 0 {
			t.Fatalf("switch %v: another portal's drive gave %+v / %+v, want a refusal both ways", on, want, got)
		}
		if got.status != want.status || got.body.Reason != want.body.Reason || got.body.Error != want.body.Error {
			t.Errorf("switch %v: with the flag %d %s %q, without %d %s %q, want the same", on,
				got.status, got.body.Reason, got.body.Error, want.status, want.body.Reason, want.body.Error)
		}
	}
	for _, on := range []bool{false, true} {
		f.st.site = agentConfigSite(on)
		own := drivesRequest(f.allocated.Drive.ID.String())
		own.Drives[0].AgentConfig = true
		drives, ref := authorizeDrives(f.srv, ctx, own)
		if ref != nil || len(drives) != 1 || !drives[0].agentConfig {
			t.Fatalf("switch %v: the portal's own drive gave %+v / %+v, want it admitted with the flag", on, drives, ref)
		}
		ref = f.srv.agentConfigRefusal(agentConfigReq(ctx), drives)
		if on && (ref == nil || ref.status != http.StatusUnprocessableEntity || ref.body.Reason != reasonDriveAgentConfigOff) {
			t.Errorf("switch on: %+v, want 422 %s", ref, reasonDriveAgentConfigOff)
		}
		if !on && ref != nil {
			t.Errorf("switch off: %+v, want none", ref)
		}
	}
}

// A run that asks for nothing never reads the site config.
func TestAgentConfig_NoAskNoSiteRead(t *testing.T) {
	ms := &multiDriveStore{driveStore: &driveStore{}}
	srv := New(Config{Store: &agentConfigSiteErrStore{ms}, Audit: &recRecorder{}, RunnerTarget: "docker"})
	r := agentConfigReq(driveMemberCtx(nil, false))
	if ref := srv.agentConfigRefusal(r, nil); ref != nil {
		t.Errorf("no drives: %+v, want none", ref)
	}
	if ref := srv.agentConfigRefusal(r, []runDrive{{target: runner.DriveTarget}}); ref != nil {
		t.Errorf("a drive that did not ask: %+v, want none", ref)
	}
	if ref := srv.agentConfigRefusal(r, flaggedDrive()); ref == nil || ref.err == nil {
		t.Errorf("a drive that asked, with the site config unreadable: %+v, want a server refusal", ref)
	}
}

func TestAgentConfig_ExtraEnvAndAudit(t *testing.T) {
	env := createRunLaunch{startFolder: "/home/agent/work/x", agentConfigDirs: "/home/agent/drive"}.extraEnv()
	if env["WARDYN_START_FOLDER"] != "/home/agent/work/x" || env[agentConfigDirsEnv] != "/home/agent/drive" || len(env) != 2 {
		t.Errorf("extraEnv = %v, want the start folder and the drive dirs", env)
	}
	if env := (createRunLaunch{agentConfigDirs: "/home/agent/drive"}).extraEnv(); len(env) != 1 || env[agentConfigDirsEnv] != "/home/agent/drive" {
		t.Errorf("extraEnv with no start folder = %v, want the drive dirs alone", env)
	}
	if env := (createRunLaunch{}).extraEnv(); env != nil {
		t.Errorf("extraEnv of a plain launch = %v, want nil", env)
	}

	drives := []runDrive{{target: runner.DriveTarget, macOS: true, agentConfig: true}}
	data := map[string]any{}
	stampDriveAudit(data, drives, false, uuid.New())
	if got, ok := data["agent_config_requested"].([]string); !ok || !slices.Equal(got, []string{runner.MacGuestPath(runner.DriveTarget)}) {
		t.Errorf("agent_config_requested = %v, want the guest's path", data["agent_config_requested"])
	}
	data = map[string]any{}
	stampDriveAudit(data, []runDrive{{target: runner.DriveTarget}}, false, uuid.New())
	if _, ok := data["agent_config_requested"]; ok {
		t.Errorf("agent_config_requested = %v, want the key absent when nothing asked", data["agent_config_requested"])
	}
}

// A preset, a template of any scope and a kept launch intent carry the flag with no edit to their doors.
func TestAgentConfig_PresetsTemplatesAndIntentsCarryIt(t *testing.T) {
	id := uuid.NewString()
	intents := map[string]map[string]json.RawMessage{
		"drive":  {"agent": json.RawMessage(`"claude"`), "drive": json.RawMessage(`{"enabled":true,"agent_config":true}`)},
		"drives": {"agent": json.RawMessage(`"claude"`), "drives": json.RawMessage(`[{"drive_id":"` + id + `","agent_config":true}]`)},
	}
	for field, intent := range intents {
		doc := mustDecodeTemplate(t, templateDocJSON(intent))
		for _, owner := range []types.TemplateOwner{testTemplateOwner("person", "alice", ""), testTemplateOwner("group", "", "eng"), testTemplateOwner("org", "", "")} {
			out, diags := validateTemplateDocument(doc, owner)
			for _, d := range diags {
				if strings.Contains(d.Path, "agent_config") {
					t.Errorf("%s in a %s template: diagnostic %s at %s: %s", field, owner.Scope, d.Reason, d.Path, d.Message)
				}
			}
			if len(diags) == 0 && !strings.Contains(string(out.Intent.Raw(field)), `"agent_config":true`) {
				t.Errorf("%s in a %s template kept %s, want agent_config", field, owner.Scope, out.Intent.Raw(field))
			}
		}
		if !strings.Contains(string(doc.Intent.Raw(field)), `"agent_config":true`) {
			t.Errorf("decoded %s = %s, want agent_config", field, doc.Intent.Raw(field))
		}
	}

	body := `{"agent":"claude-code","task":"t","drives":[{"drive_id":"` + id + `","agent_config":true}]}`
	view, err := presetView(types.LaunchPreset{Name: "p", Version: 1, Request: json.RawMessage(body)})
	if err != nil || len(view.Request.Drives) != 1 || !view.Request.Drives[0].AgentConfig {
		t.Errorf("preset view = %+v, %v, want drives[0].agent_config", view.Request.Drives, err)
	}

	li := launchIntentFor([]byte(body))
	if li.reason != "" || li.doc == nil {
		t.Fatalf("launch intent refused: %q %v", li.reason, li.refusals)
	}
	var kept struct {
		Intent map[string]json.RawMessage `json:"intent"`
	}
	if err := json.Unmarshal(li.doc, &kept); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kept.Intent["drives"]), `"agent_config":true`) {
		t.Errorf("kept drives = %s, want agent_config", kept.Intent["drives"])
	}
}
