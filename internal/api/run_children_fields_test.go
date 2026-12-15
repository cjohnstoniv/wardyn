// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func childFieldJSONTag(f reflect.StructField) string {
	return strings.Split(f.Tag.Get("json"), ",")[0]
}

func TestChildRunFieldListsCoverCreateRunRequest(t *testing.T) {
	lists := map[string][]string{
		"set": childRunSetFields, "intent": childRunIntentFields,
		"row": childRunRowFields, "refused": childRunRefusedFields,
	}
	typ := reflect.TypeOf(client.CreateRunRequest{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		tag := childFieldJSONTag(typ.Field(i))
		if tag == "" || tag == "-" {
			continue
		}
		seen[tag] = true
		var in []string
		for name, l := range lists {
			if slices.Contains(l, tag) {
				in = append(in, name)
			}
		}
		if len(in) != 1 {
			t.Errorf("json field %q is in %d child run lists %v, want exactly one", tag, len(in), in)
		}
	}
	for name, l := range lists {
		for _, tag := range l {
			if !seen[tag] {
				t.Errorf("list %s names %q, which is not a CreateRunRequest field", name, tag)
			}
		}
	}
}

// fillChildFieldsNonZero sets every settable field of v to a non-zero value.
func fillChildFieldsNonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillChildFieldsNonZero(v.Elem())
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillChildFieldsNonZero(s.Index(0))
		v.Set(s)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fillChildFieldsNonZero(v.Index(i))
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).CanSet() {
				fillChildFieldsNonZero(v.Field(i))
			}
		}
	}
}

func TestCopyChildIntentFieldsCopiesExactlyItsList(t *testing.T) {
	var src, dst client.CreateRunRequest
	fillChildFieldsNonZero(reflect.ValueOf(&src).Elem())
	copyChildIntentFields(&dst, &src)
	typ := reflect.TypeOf(dst)
	for i := 0; i < typ.NumField(); i++ {
		tag := childFieldJSONTag(typ.Field(i))
		got := !reflect.ValueOf(dst).Field(i).IsZero()
		if want := slices.Contains(childRunIntentFields, tag); got != want {
			t.Errorf("field %q: copied=%v, want %v", tag, got, want)
		}
	}
}

func TestChildRunRequestTakesRowFields(t *testing.T) {
	runner, pool, unit := uuid.New(), uuid.New(), uuid.New()
	parent := types.AgentRun{
		ConfinementClass: types.ConfinementClass("standard"), Placement: types.PlacementLocal,
		RunnerID: &runner, RunnerPoolID: &pool, UnitID: &unit,
	}
	got := childRunRequest(client.CreateRunRequest{}, client.CreateRunRequest{}, parent)
	if got.RunnerID != runner.String() || got.RunnerPoolID != pool.String() || got.RunIn != unit.String() {
		t.Errorf("runner/pool/unit = %q/%q/%q", got.RunnerID, got.RunnerPoolID, got.RunIn)
	}
	if got.Placement != client.Placement(types.PlacementLocal) || got.ConfinementClass != "standard" {
		t.Errorf("placement/confinement = %q/%q", got.Placement, got.ConfinementClass)
	}
	if got.MacOSBase != "" || got.WindowsImage != "" {
		t.Errorf("macos_base/windows_image = %q/%q, want empty", got.MacOSBase, got.WindowsImage)
	}
}

func TestChildRunRequestAgentTaskTakesBodyTask(t *testing.T) {
	intent := client.CreateRunRequest{Workload: &client.RunWorkload{Kind: client.WorkloadAgentTask, Agent: "claude-code", Task: "parent"}}
	got := childRunRequest(client.CreateRunRequest{Task: "t"}, intent, types.AgentRun{})
	if got.Workload == nil || got.Workload.Task != "t" || got.Task != "" {
		t.Fatalf("workload=%+v task=%q, want workload task t and empty task", got.Workload, got.Task)
	}
	if intent.Workload.Task != "parent" {
		t.Errorf("intent workload changed to %q", intent.Workload.Task)
	}
	plain := childRunRequest(client.CreateRunRequest{Task: "t"}, client.CreateRunRequest{}, types.AgentRun{})
	if plain.Task != "t" {
		t.Errorf("Task = %q, want t", plain.Task)
	}
}
