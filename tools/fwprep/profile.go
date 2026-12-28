// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FirmwareProfile describes one firmware for one device: found in an IPSW by `fwprep inspect`,
// what `fwprep install` goes by, and kept in the root it makes (profileFile beside the IOKit
// registry) for the boot and the app. This is the only definition of it: the app and the
// scripts read its JSON.

// profileSchema is raised when a field changes its meaning or goes; one that is added does not
// raise it. A kept profile of an older schema is made again from its root (ensureProfile),
// which has all that a profile says of an installed firmware.
const profileSchema = 1

const profileFile = "firmware.json"

type firmwareProfile struct {
	Schema        int             `json:"schema"`
	OS            profileOS       `json:"os"`
	Device        profileDevice   `json:"device"`
	Archive       *profileArchive `json:"archive,omitempty"`    // of an IPSW; none for a root met without one
	Filesystem    *profileVolumes `json:"filesystem,omitempty"` // once the volumes were looked into
	SharedCache   *profileCache   `json:"sharedCache,omitempty"`
	Capabilities  []capability    `json:"capabilities"`
	Compatibility compatibility   `json:"compatibility"`
	Storage       *profileStorage `json:"storage,omitempty"`
	Installation  *installation   `json:"installation,omitempty"`
}

type profileOS struct {
	Family  string `json:"family"`
	Version string `json:"version"`
	Build   string `json:"build"`
	Kernel  string `json:"kernel,omitempty"` // the kernel's version string, where it is known
}

type profileDevice struct {
	ProductType string `json:"productType"`
	BoardConfig string `json:"boardConfig,omitempty"`
	BoardID     uint64 `json:"boardID,omitempty"`
	ChipID      uint64 `json:"chipID,omitempty"`
	Variant     string `json:"variant,omitempty"`
}

type profileMember struct {
	Path           string `json:"path"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize"`
	Compression    string `json:"compression"`
	Container      string `json:"container,omitempty"`
}

type profileArchive struct {
	Kind        string         `json:"kind"` // "ipsw" or "ota"
	Size        int64          `json:"size"`
	Fingerprint string         `json:"fingerprint"` // of the archive and the choice in it: install -expect
	DeviceTree  *profileMember `json:"deviceTree,omitempty"`
	System      *profileMember `json:"system,omitempty"`
	OSCryptex   *profileMember `json:"osCryptex,omitempty"`
	AppCryptex  *profileMember `json:"appCryptex,omitempty"`
	KernelCache *profileMember `json:"kernelCache,omitempty"`
}

type profileVolumes struct {
	Layout   string `json:"layout"`   // "cryptex" or "system": where the shared cache is
	JobCache bool   `json:"jobCache"` // launchd's /System/Library/xpc/launchd.plist
	Shell    string `json:"shell,omitempty"`
}

type profileCache struct {
	Directory     string `json:"directory"`
	OnCryptex     bool   `json:"onCryptex"`
	Architecture  string `json:"architecture"`
	UUID          string `json:"uuid,omitempty"`
	Files         int    `json:"files,omitempty"`
	SlideVersions []int  `json:"slideVersions,omitempty"`
	Patches       string `json:"patches,omitempty"` // "known" or "none"
}

type profileStorage struct {
	Unpacked  uint64 `json:"unpacked"`  // what an install writes, about
	Temporary uint64 `json:"temporary"` // compressed images, inflated beside it
	Needed    uint64 `json:"needed"`    // free storage to start with: the above and room for the Data volume
	Exact     bool   `json:"measured"`  // from an install of this very firmware, not an estimate
}

type installation struct {
	Source      string `json:"source"` // "catalog", "ipsw", or "migrated": a root of before there were profiles
	InstalledAt string `json:"installedAt,omitempty"`
}

// osFamily is a model's system.
func osFamily(product string) string {
	for _, f := range []struct{ prefix, family string }{
		{"iPhone", "iOS"}, {"iPod", "iOS"}, {"iPad", "iPadOS"}, {"Watch", "watchOS"}, {"AppleTV", "tvOS"},
		{"HomeAccessory", "HomeView Software"}, {"Mac", "macOS"}, {"VirtualMac", "macOS"},
		{"AudioAccessory", "audioOS"}, {"RealityDevice", "visionOS"}, {"iBridge", "bridgeOS"},
	} {
		if strings.HasPrefix(product, f.prefix) {
			return f.family
		}
	}
	return ""
}

func (p *firmwareProfile) mac() bool { return p.OS.Family == "macOS" }

// profile describes one of the archive's identities.
func (a *ipsw) profile(id *buildIdentity, withKernel bool) (*firmwareProfile, error) {
	p := &firmwareProfile{
		Schema: profileSchema,
		OS:     profileOS{Family: osFamily(id.ProductType), Version: a.version, Build: a.build},
		Device: profileDevice{id.ProductType, id.BoardConfig, id.BoardID, id.ChipID, id.Variant},
	}
	ar := &profileArchive{Kind: "ipsw", Size: a.size, Fingerprint: a.fingerprint(id)}
	p.Archive = ar
	for _, m := range []struct {
		component string
		to        **profileMember
		image     bool
		required  bool
	}{
		{componentTree, &ar.DeviceTree, false, true},
		{componentSystem, &ar.System, true, true},
		{componentOSCryptex, &ar.OSCryptex, true, true}, // where the manifest has one, the shared cache is in it
		{componentAppCryptex, &ar.AppCryptex, true, false},
		{componentKernel, &ar.KernelCache, false, false},
	} {
		name := id.Members[m.component]
		if name == "" {
			if m.component == componentTree || m.component == componentSystem {
				return nil, failf(failMissingMember, "the manifest names no %s for %s", m.component, id.ProductType)
			}
			continue
		}
		f, err := a.member(name)
		if err != nil {
			if !m.required && codeOf(err) == failMissingMember {
				a.warn("%s: %v", m.component, err)
				continue
			}
			return nil, err
		}
		pm := &profileMember{Path: name, Size: f.UncompressedSize64, CompressedSize: f.CompressedSize64, Compression: zipMethod(f.Method)}
		if m.image {
			pm.Container = a.container(name)
		}
		*m.to = pm
	}
	if withKernel {
		p.OS.Kernel = a.kernelVersion(id)
	}
	p.Storage = estimateStorage(p)
	p.evaluate(nil)
	return p, nil
}

// container is what an image in the archive is. Of a compressed one only the start is looked
// at, which tells an encrypted archive from the rest.
func (a *ipsw) container(name string) string {
	f, err := a.member(name)
	if err != nil {
		return "unknown"
	}
	if zipMethod(f.Method) == "stored" {
		r, n, err := a.section(name)
		if err != nil {
			return "unknown"
		}
		return imageContainer(r, n)
	}
	r, err := f.Open()
	if err != nil {
		return "unknown"
	}
	defer r.Close()
	head := make([]byte, 64)
	if n, _ := r.Read(head); n < 8 {
		return "unknown"
	}
	c := imageContainer(bytes.NewReader(head), int64(len(head)))
	if c == "unknown" && strings.HasSuffix(name, ".dmg") {
		return "udif" // its mark is at its end; opening it says for certain
	}
	return c
}

// Storage ------------------------------------------------------------------------------

// What the preparation writes for each byte of an image: files that are compressed in the
// volume are not in a root. The most of the firmwares measured (Device.java's
// installWeights): 2.23 times a System volume, the watch's, and 2.67 times an OS cryptex, the
// Mac's; rounded up.
const (
	systemGrowth  = 23 // tenths
	cryptexGrowth = 27
	// The Data volume of a first boot, the caches of a GPU and room to go on.
	storageReserve = 10 << 30
)

func estimateStorage(p *firmwareProfile) *profileStorage {
	a := p.Archive
	if a == nil || a.System == nil {
		return nil
	}
	s := &profileStorage{Unpacked: a.System.Size / 10 * systemGrowth}
	for _, m := range []*profileMember{a.OSCryptex, a.AppCryptex} {
		if m != nil {
			s.Unpacked += m.Size / 10 * cryptexGrowth
		}
	}
	if k := knownBuildOf(p); k != nil && k.unpacked != 0 {
		s.Unpacked, s.Exact = k.unpacked, true
	}
	for _, m := range []*profileMember{a.System, a.OSCryptex, a.AppCryptex} {
		if m != nil && m.Compression != "stored" {
			s.Temporary += m.Size
		}
	}
	s.Needed = s.Unpacked + s.Temporary + storageReserve
	return s
}

// Kept in a root -----------------------------------------------------------------------

func profilePath(root string) string { return filepath.Join(root, registryDir, profileFile) }

func (p *firmwareProfile) save(root string) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, registryDir), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(profilePath(root), append(b, '\n'))
}

var (
	errProfileNewer = errors.New("the firmware profile was made by a newer iDroid")
	errProfileOld   = errors.New("the firmware profile is of an older schema")
)

func parseProfile(b []byte) (*firmwareProfile, error) {
	var head struct{ Schema int }
	if err := json.Unmarshal(b, &head); err != nil {
		return nil, fmt.Errorf("firmware profile: %w", err)
	}
	switch {
	case head.Schema > profileSchema:
		return nil, fmt.Errorf("%w (schema %d, this one reads %d)", errProfileNewer, head.Schema, profileSchema)
	case head.Schema < profileSchema:
		return nil, errProfileOld
	}
	p := &firmwareProfile{}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("firmware profile: %w", err)
	}
	if p.Device.ProductType == "" || p.OS.Build == "" {
		return nil, errors.New("firmware profile: no device or build")
	}
	return p, nil
}

func loadProfile(root string) (*firmwareProfile, error) {
	b, err := os.ReadFile(profilePath(root))
	if err != nil {
		return nil, err
	}
	return parseProfile(b)
}

// describeRoot makes the profile of an installed root from the root itself: what an install by
// an older iDroid, or one brought from elsewhere, does not keep.
func describeRoot(root string) (*firmwareProfile, error) {
	v := dirView{root}
	sv, err := readSystemVersion(v)
	if err != nil {
		return nil, fmt.Errorf("the root's system version: %w", err)
	}
	if sv.ProductBuildVersion == "" {
		return nil, failf(failMetadata, "SystemVersion.plist: missing ProductBuildVersion")
	}
	p := &firmwareProfile{Schema: profileSchema, Installation: &installation{Source: "migrated"}}
	p.OS = profileOS{Version: sv.ProductVersion, Build: sv.ProductBuildVersion}
	p.Device.ProductType = phoneModel // a root with neither file is the phone's (writeIdentity)
	id := readIdentity(root)
	if id["machine"] != "" {
		p.Device.ProductType, p.Device.BoardConfig = id["machine"], strings.ToLower(id["board"])
	}
	if dt, _, err := readDeviceTree(filepath.Join(root, registryDir, registryTree)); err == nil {
		if m, _ := dt.prop("model"); cstr(m) != "" {
			c, _ := dt.prop("compatible")
			p.Device.ProductType, p.Device.BoardConfig = cstr(m), strings.ToLower(cstr(c))
		}
	}
	if darwinRelease(id["kern_version"]) != "" {
		p.OS.Kernel = id["kern_version"]
	}
	p.OS.Family = osFamily(p.Device.ProductType)
	if err := p.probeRoot(root); err != nil {
		return nil, err
	}
	return p, nil
}

// probeRoot fills in what the root's own files say, and evaluates the profile with it.
func (p *firmwareProfile) probeRoot(root string) error {
	dir, _ := cryptexDir(root, "OS", p.mac())
	found := &probed{system: dirView{root}}
	if names, err := (dirView{root}).list(dir); err == nil && len(names) > 0 {
		found.cryptex = dirView{filepath.Join(root, dir)}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return p.probe(found)
}

// ensureProfile is the root's profile: the one kept, or, where there is none that this fwprep
// reads, one made of the root and kept from now on. A newer iDroid's is left as it is.
func ensureProfile(root string) (*firmwareProfile, error) {
	p, err := loadProfile(root)
	if err == nil {
		return p, nil
	}
	if errors.Is(err, errProfileNewer) {
		return nil, err
	}
	if p, err = describeRoot(root); err != nil {
		return nil, err
	}
	return p, p.save(root)
}

// profileCmd prints an installed root's profile.
func profileCmd(args []string) error {
	fl := flag.NewFlagSet("profile", flag.ExitOnError)
	root := fl.String("root", "", "the installed root")
	fl.Parse(args)
	if *root == "" || fl.NArg() != 0 {
		usage()
	}
	p, err := ensureProfile(*root)
	if err != nil {
		return err
	}
	r, err := loadReport(*root)
	if err != nil {
		return err
	}
	p.evaluate(r)
	return printJSON(struct {
		*firmwareProfile
		Milestones []milestone `json:"milestones"`
	}{p, r.all()})
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(v)
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
