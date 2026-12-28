// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// How far a firmware got, step by step: each milestone is recorded for itself, so that a
// system that was installed is not taken for one that boots. fwprep records its own; the app
// records the boot's with `fwprep report -set`.

type milestoneID string

const (
	msRecognized  milestoneID = "firmware-recognized"
	msMetadata    milestoneID = "metadata-parsed"
	msHardware    milestoneID = "hardware-identified"
	msArchive     milestoneID = "archive-layout-supported"
	msFilesystem  milestoneID = "filesystem-supported"
	msPreparation milestoneID = "preparation-completed"
	msInstalled   milestoneID = "installation-completed"
	msKernel      milestoneID = "kernel-initialized"
	msLaunchd     milestoneID = "launchd-started"
	msServices    milestoneID = "services-initialized"
	msSpringBoard milestoneID = "springboard-started"
	msHome        milestoneID = "home-screen"
	msApps        milestoneID = "applications-launched"
	msStable      milestoneID = "stable-runtime"
)

// In the order a firmware reaches them.
var milestones = []milestoneID{msRecognized, msMetadata, msHardware, msArchive, msFilesystem, msPreparation,
	msInstalled, msKernel, msLaunchd, msServices, msSpringBoard, msHome, msApps, msStable}

const (
	msReached = "reached"
	msFailed  = "failed"
	msPending = "not-reached"
)

type milestone struct {
	ID     milestoneID `json:"id"`
	State  string      `json:"state"`
	At     string      `json:"at,omitempty"`
	Detail string      `json:"detail,omitempty"`
}

const reportSchema = 1
const reportFile = "compatibility.json"

type report struct {
	Schema     int           `json:"schema"`
	Build      string        `json:"build,omitempty"` // of the system the milestones are of
	Milestones []milestone   `json:"milestones"`
	Failure    *failureNote  `json:"failure,omitempty"`
	Profile    *profileBrief `json:"firmware,omitempty"`
}

type failureNote struct {
	Stage   milestoneID `json:"stage"`
	Step    string      `json:"step,omitempty"` // of an install: system, cryptex, cache, registry, data
	Code    failureCode `json:"code"`
	Message string      `json:"message"`
}

type profileBrief struct {
	ProductType   string        `json:"productType"`
	Version       string        `json:"version"`
	Build         string        `json:"build"`
	Capabilities  []capability  `json:"capabilities"`
	Compatibility compatibility `json:"compatibility"`
}

func newReport() *report { return &report{Schema: reportSchema} }

func (r *report) set(id milestoneID, state, detail string) {
	m := milestone{id, state, now(), detail}
	if i := slices.IndexFunc(r.Milestones, func(m milestone) bool { return m.ID == id }); i >= 0 {
		r.Milestones[i] = m
		return
	}
	r.Milestones = append(r.Milestones, m)
}

// all is every milestone in its order, those nothing is known of as not reached.
func (r *report) all() []milestone {
	var out []milestone
	for _, id := range milestones {
		m := milestone{ID: id, State: msPending}
		if r != nil {
			if i := slices.IndexFunc(r.Milestones, func(m milestone) bool { return m.ID == id }); i >= 0 {
				m = r.Milestones[i]
			}
		}
		out = append(out, m)
	}
	return out
}

// outcome says whether the Home Screen was reached, and the first milestone that failed.
func (r *report) outcome() (home bool, failed *milestone) {
	for _, m := range r.all() {
		if m.State == msFailed && failed == nil {
			failed = &m
		}
		home = home || m.ID == msHome && m.State == msReached
	}
	return
}

// beginBoot forgets the boot's milestones and what failed: they are the last boot's.
func (r *report) beginBoot() {
	first := slices.Index(milestones, msKernel)
	r.Milestones = slices.DeleteFunc(r.Milestones, func(m milestone) bool {
		return slices.Index(milestones, m.ID) >= first
	})
	r.Failure = nil
}

func (r *report) describe(p *firmwareProfile) {
	r.Build = p.OS.Build
	r.Profile = &profileBrief{p.Device.ProductType, p.OS.Version, p.OS.Build, p.Capabilities, p.Compatibility}
}

func (r *report) write(path string) error {
	out := *r
	out.Milestones = r.all()
	b, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

func reportPath(root string) string { return filepath.Join(root, registryDir, reportFile) }

// loadReport is the root's report; an empty one where there is none, it is damaged, or it is
// of another build (a root's report says nothing of the firmware put in its place).
func loadReport(root string) (*report, error) {
	b, err := os.ReadFile(reportPath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return newReport(), nil
	}
	if err != nil {
		return nil, err
	}
	r := newReport()
	if err := json.Unmarshal(b, r); err != nil || r.Schema != reportSchema {
		fmt.Fprintf(os.Stderr, "fwprep: the compatibility report cannot be read: starting it again\n")
		return newReport(), nil
	}
	r.Milestones = slices.DeleteFunc(r.Milestones, func(m milestone) bool { return m.State == msPending })
	return r, nil
}

type settings []string

func (s *settings) String() string     { return strings.Join(*s, " ") }
func (s *settings) Set(v string) error { *s = append(*s, v); return nil }

// reportCmd records milestones of an installed root and prints its report.
func reportCmd(args []string) error {
	fl := flag.NewFlagSet("report", flag.ExitOnError)
	root := fl.String("root", "", "the installed root")
	boot := fl.Bool("boot", false, "a new boot begins: forget the last one's milestones")
	var set settings
	fl.Var(&set, "set", "MILESTONE=reached|failed[:DETAIL], again for each")
	fl.Parse(args)
	if *root == "" || fl.NArg() != 0 {
		usage()
	}
	r, err := loadReport(*root)
	if err != nil {
		return err
	}
	if *boot {
		r.beginBoot()
	}
	for _, s := range set {
		id, value, _ := strings.Cut(s, "=")
		state, detail, _ := strings.Cut(value, ":")
		if !slices.Contains(milestones, milestoneID(id)) || state != msReached && state != msFailed {
			return fmt.Errorf("not a milestone: %q", s)
		}
		r.set(milestoneID(id), state, detail)
		if state == msFailed {
			r.Failure = &failureNote{Stage: milestoneID(id), Code: failOther, Message: detail}
		}
	}
	p, err := ensureProfile(*root)
	if err != nil {
		return err
	}
	p.evaluate(r)
	r.describe(p)
	if *boot || len(set) > 0 {
		if err := r.write(reportPath(*root)); err != nil {
			return err
		}
	}
	r.Milestones = r.all()
	return printJSON(r)
}
