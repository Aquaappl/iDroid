// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The device ikernel answers as (kernel/identity.h), where the root's firmware is not the
// one iDroid was made for: the device tree's model, board and target type, the system and
// kernel version of the root, and the panel. A root of the phone's known build has no such
// file, and ikernel answers as it always has; one of another build for the phone has it.
const identityFile = "identity"

const phoneModel = "iPhone14,7"

// The built-in panels, in pixels and pixels an inch, by model (Apple's published sizes).
var panels = map[string][3]int{
	"HomeAccessory17,1": {1088, 1088, 220},
	"AppleTV14,1":       {3840, 2160, 160},
	"Watch7,1":          {352, 430, 326}, "Watch7,3": {352, 430, 326}, // Series 9, 41 mm
	"Watch7,2": {396, 484, 326}, "Watch7,4": {396, 484, 326}, // Series 9, 45 mm
	"Watch7,5":       {410, 502, 338},   // Ultra 2
	"MacBookAir10,1": {2560, 1600, 227}, // MacBook Air 13" M1
	// iPad mini (6th generation)
	"iPad14,1": {1488, 2266, 326}, "iPad14,2": {1488, 2266, 326},
	phoneModel: {1170, 2532, 460},
}

// writeIdentity writes or removes the identity beside the registry in dir, which is
// System/Library/Caches/idroid of a root (or of a directory with nothing else in it).
func writeIdentity(dir string, dt *dtNode) error {
	path := filepath.Join(dir, identityFile)
	m, _ := dt.prop("model")
	model := cstr(m)
	root := filepath.Join(dir, "../../../..")
	sv, svErr := readSystemVersion(dirView{root})
	if model == "" || model == phoneModel &&
		(svErr != nil || sv.ProductBuildVersion == "" || sv.ProductBuildVersion == knownBuilds[phoneModel].build) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	c, _ := dt.prop("compatible")
	t, _ := dt.prop("target-type")
	lines := []string{"machine=" + model, "board=" + cstr(c), "target_type=" + cstr(t)}
	if strings.HasPrefix(model, "Watch") {
		lines = append(lines, "hostname=Apple-Watch")
	} else if model == "HomeAccessory17,1" {
		lines = append(lines, "hostname=HomeView")
	} else if strings.HasPrefix(model, "AppleTV") {
		lines = append(lines, "hostname=Apple-TV")
	} else if strings.HasPrefix(model, "Mac") {
		lines = append(lines, "hostname=Mac")
	}
	if strings.HasPrefix(model, "iPad") {
		lines = append(lines, "hostname=iPad")
	}
	if svErr == nil {
		lines = append(lines, "os_version="+sv.ProductVersion, "os_build="+sv.ProductBuildVersion)
	}
	// The kernel's own version string, where the firmware it came with was looked into.
	if v := rootKernel(root); v != "" {
		lines = append(lines, "kern_version="+v)
	}
	if p, ok := panels[model]; ok {
		lines = append(lines, fmt.Sprintf("panel_width=%d", p[0]), fmt.Sprintf("panel_height=%d", p[1]),
			fmt.Sprintf("panel_ppi=%d", p[2]))
	}
	return writeFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"))
}

// rootKernel is the kernel version string the root's profile keeps, or "".
func rootKernel(root string) string {
	if p, err := loadProfile(root); err == nil && darwinRelease(p.OS.Kernel) != "" {
		return p.OS.Kernel
	}
	return ""
}

// readIdentity is a root's identity file; empty where it has none.
func readIdentity(root string) map[string]string {
	id := map[string]string{}
	b, err := os.ReadFile(filepath.Join(root, registryDir, identityFile))
	if err != nil {
		return id
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			id[k] = strings.TrimSpace(v)
		}
	}
	return id
}

// refreshIdentity writes the identity of a root whose system is not the one its identity says:
// a phone's root of another build that an older fwprep left without one.
func refreshIdentity(root string) (bool, error) {
	dir := filepath.Join(root, registryDir)
	sv, err := readSystemVersion(dirView{root})
	if err != nil || sv.ProductBuildVersion == "" {
		return false, nil // nothing to go by: as it was
	}
	id := readIdentity(root)
	build := id["os_build"]
	if build == "" {
		build = knownBuilds[phoneModel].build // ikernel's own
	}
	if build == sv.ProductBuildVersion {
		return false, nil
	}
	dt, _, err := readDeviceTree(filepath.Join(dir, registryTree))
	if err != nil {
		if id["machine"] != "" {
			return false, nil
		}
		// Neither: the phone's root, of before the tree was kept.
		dt = &dtNode{props: []dtProp{{name: "model", value: []byte(phoneModel + "\x00")},
			{name: "compatible", value: []byte("D27AP\x00")}, {name: "target-type", value: []byte("D27\x00")}}}
	}
	return true, writeIdentity(dir, dt)
}
