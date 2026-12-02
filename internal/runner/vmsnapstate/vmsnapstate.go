// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package vmsnapstate is what a Linux VM snapshot leaves on the runner's disk for the next runner process: a
// pending-thaw marker for each guest frozen for a cut, and the start sweep's list of what an earlier process
// left. The docker driver acts on both; this package only reads and writes the files.
package vmsnapstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// thawsDir, under the VM state directory, holds one marker per guest a cut froze and has not yet seen thawed.
// The runner's own directory: no VM mounts it.
const thawsDir = "thaws"

// Thaw is one pending thaw: the run whose guest was frozen, the cut that froze it, and the id of the QEMU
// container that guest ran in, so a later process thaws only that same VM.
type Thaw struct {
	RunID       uuid.UUID `json:"run_id"`
	SnapshotID  uuid.UUID `json:"snapshot_id"`
	ContainerID string    `json:"container_id"`
}

// Marker is a pending thaw read from its file.
type Marker struct {
	Path string
	Thaw Thaw
}

// thawPath is the marker file of t: one per cut, so a cut in a later process never shares an earlier one's file.
func thawPath(stateDir string, t Thaw) string {
	return filepath.Join(stateDir, thawsDir, t.RunID.String()+"."+t.SnapshotID.String()+".json")
}

// WriteThaw records t before its guest is frozen and returns the marker's path. The file appears whole or not
// at all (a synced temporary file renamed into place, the directory synced after), so a crash at any point
// leaves either no marker or a complete one.
func WriteThaw(stateDir string, t Thaw) (string, error) {
	if t.RunID == uuid.Nil || t.SnapshotID == uuid.Nil || t.ContainerID == "" {
		return "", errors.New("vmsnapstate: a pending thaw needs its run, its cut and its VM's container")
	}
	dir := filepath.Join(stateDir, thawsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, t.RunID.String()+".tmp-")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	path := thawPath(stateDir, t)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// RemoveThaw deletes the marker at path once its guest is seen thawed, or its VM gone. A marker already gone
// is not an error.
func RemoveThaw(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RunThaws is runID's markers, at the run's teardown. A marker of the run that cannot be read or decoded is in
// bad, never guessed at, and err is a failure to list the markers at all: either leaves undecided whether that
// run's guest has a pending thaw.
func RunThaws(stateDir string, runID uuid.UUID) (marks []Marker, bad []string, err error) {
	return listThaws(stateDir, runID.String()+".")
}

// listThaws reads every marker whose file name starts with prefix: the readable ones, the paths of those it
// cannot read or decode, and a failure to list the directory. A directory not there holds none.
func listThaws(stateDir, prefix string) (marks []Marker, bad []string, err error) {
	dir := filepath.Join(stateDir, thawsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(dir, name)
		m, rerr := ReadThaw(p)
		if rerr != nil {
			bad = append(bad, p)
			continue
		}
		marks = append(marks, m)
	}
	return marks, bad, nil
}

// StateDir is the VM state directory the marker is kept under.
func (m Marker) StateDir() string { return filepath.Dir(filepath.Dir(m.Path)) }

// ErrInvalid marks a marker file that was read but does not decode, or does not name its run, cut and VM as its
// file name does: it never says which VM to thaw. Any other ReadThaw error is the read's own, which may pass.
var ErrInvalid = errors.New("vmsnapstate: not a valid pending-thaw marker")

// ReadThaw reads the marker at path. A marker whose run or VM it does not name is an error, never a guess.
func ReadThaw(path string) (Marker, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Marker{}, err
	}
	var t Thaw
	if err := json.Unmarshal(b, &t); err != nil {
		return Marker{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if t.RunID == uuid.Nil || t.ContainerID == "" || path != thawPath(Marker{Path: path}.StateDir(), t) {
		return Marker{}, fmt.Errorf("%w: it does not name its run, cut and VM as its file does", ErrInvalid)
	}
	return Marker{Path: path, Thaw: t}, nil
}

// RunOf is the run a marker's file name gives, or false: what a marker that cannot be read still says.
func RunOf(path string) (uuid.UUID, bool) {
	name, _, ok := strings.Cut(filepath.Base(path), ".")
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(name)
	return id, err == nil && id.String() == name
}

// Target is a copy target found in a run's disk part.
type Target struct {
	File string
	// Dir is the run's directory, and RunID the run its name gives.
	Dir   string
	RunID uuid.UUID
}

// Leftovers is what the start sweep may act on: read before this process accepts snapshot work, so nothing this
// process makes later is in it.
type Leftovers struct {
	// StateDir is the VM state directory they were read under.
	StateDir string
	// Half are half-kept layer directories and half-written markers.
	Half    []string
	Targets []Target
	Thaws   []Marker
	// BadThaws are the markers that could not be read or decoded, and ThawsErr a failure to list the markers at
	// all: the inventory of pending thaws is not complete while either is set.
	BadThaws []string
	ThawsErr error
}

// Capture lists what earlier runner processes left under the VM state directory stateDir.
func Capture(stateDir string) Leftovers {
	l := Leftovers{StateDir: stateDir}
	for _, pat := range []string{filepath.Join(stateDir, "snapshots", "*.tmp-*"), filepath.Join(stateDir, thawsDir, "*.tmp-*")} {
		half, _ := filepath.Glob(pat)
		l.Half = append(l.Half, half...)
	}
	files, _ := filepath.Glob(filepath.Join(stateDir, "runs", "*", "disk", "snap-*.qcow2"))
	for _, f := range files {
		dir := filepath.Dir(filepath.Dir(f))
		runID, err := uuid.Parse(filepath.Base(dir))
		if err != nil {
			continue
		}
		l.Targets = append(l.Targets, Target{File: f, Dir: dir, RunID: runID})
	}
	l.Thaws, l.BadThaws, l.ThawsErr = listThaws(stateDir, "")
	return l
}

// Run is one run's share of the leftovers: its pending thaws, then its copy targets.
type Run struct {
	Thaws   []Marker
	Targets []Target
}

// ByRun groups the thaws and targets by run, so each run's thaws are reconciled before its targets go.
func (l Leftovers) ByRun() map[uuid.UUID]Run {
	out := map[uuid.UUID]Run{}
	for _, m := range l.Thaws {
		r := out[m.Thaw.RunID]
		r.Thaws = append(r.Thaws, m)
		out[m.Thaw.RunID] = r
	}
	for _, t := range l.Targets {
		r := out[t.RunID]
		r.Targets = append(r.Targets, t)
		out[t.RunID] = r
	}
	return out
}
