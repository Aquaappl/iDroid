// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"strconv"
	"strings"
)

// Whether iDroid can prepare and boot a firmware, decided by what the firmware has and what
// this fwprep and ikernel can do with it. Builds are named in one place only (knownBuilds),
// and only to say which have been seen to work: a build that is not there is judged by its
// capabilities, and is never called verified.

type capabilityState string

const (
	present capabilityState = "present"
	missing capabilityState = "missing"
	unknown capabilityState = "unknown" // needs a look into the volumes, or a boot
)

type capability struct {
	ID       string          `json:"id"`
	Required bool            `json:"required"`
	State    capabilityState `json:"state"`
	Detail   string          `json:"detail,omitempty"`
}

type status string

const (
	statusVerified     status = "verified"
	statusExperimental status = "experimental"
	statusUntested     status = "untested"
	statusPartial      status = "partially-supported"
	statusUnsupported  status = "unsupported"
	statusFailed       status = "failed"
)

type compatibility struct {
	Status status `json:"status"`
	// Installable is whether an install may be tried: nothing required is known to be missing.
	Installable bool     `json:"installable"`
	Reasons     []string `json:"reasons"`
}

// knownBuild is a firmware iDroid was made with.
type knownBuild struct {
	version, build string
	cacheUUID      string
	status         status
	unpacked       uint64 // bytes an install writes, measured (Device.java's installWeights)
}

var knownBuilds = map[string]knownBuild{
	phoneDevice:         {"27.2.1", "24B156", phoneCacheUUID, statusVerified, 14_487_942_246 + 6_388_701_698},
	"iPad14,1":          {"27.2.1", "24B156", padCacheUUID, statusExperimental, 14_487_942_246 + 6_388_701_698},
	"Watch7,1":          {"27.2", "24S118", "5d2c3c24243038ad87c8de1e45cab89c", statusExperimental, 11_201_016_522},
	macDevice:           {"27.2.1", "26B131", macCacheUUID, statusExperimental, 18_000_000_000 + 6_440_000_000},
	"HomeAccessory17,1": {"27.3", "24V669", "547d8c2fd4093c43925b559e06c4c148", statusExperimental, 13_322_605_482},
	tvDevice:            {"27.3", "24K312", "ea61f97a47773ae1b13f1679d66c1aba", statusExperimental, 11_990_000_000},
}

// knownBuildOf is the known build the profile is of, or nil. Where the shared cache has been
// looked at it must be that build's too.
func knownBuildOf(p *firmwareProfile) *knownBuild {
	k, ok := knownBuilds[p.Device.ProductType]
	if !ok || k.build != p.OS.Build || p.SharedCache != nil && p.SharedCache.UUID != k.cacheUUID {
		return nil
	}
	return &k
}

// The kernel interface ikernel implements: Darwin 27's (kernel/gen, docs/version-independence.md).
// Not a gate. System call and MIG numbers are kept from one release to the next, and what a
// new release adds shows in a boot, so another release is untested, not refused.
const interfaceDarwin = "27"

// oldestRelease is the first iOS iDroid is for, and with it the other systems' of that year:
// its own programs inside the guest (guest/) are built for 27.0, and an older one does not load
// them. There is no upper end: a later release is judged by what it has.
const oldestRelease = 27

// slideFormat is the chained-pointer format prepareCacheFile rebases (applySlide).
const slideFormat = 5

// probed is a firmware's volumes, of images or of a root. cryptex is nil where there is none.
type probed struct{ system, cryptex volumeView }

// probe looks into the volumes and evaluates the profile with what is there. An error is a
// volume that cannot be read; one that lacks something is the evaluation's to say.
func (p *firmwareProfile) probe(v *probed) error {
	fs := &profileVolumes{Layout: "system"}
	var cache *profileCache
	var err error
	if v.cryptex != nil {
		if cache, err = probeCache(v.cryptex); err != nil {
			return failf(failUnsupportedForm, "OS cryptex: %w", err)
		}
		if cache != nil {
			cache.OnCryptex, fs.Layout = true, "cryptex"
		}
	}
	if cache == nil {
		if cache, err = probeCache(v.system); err != nil {
			return failf(failUnsupportedForm, "system volume: %w", err)
		}
	}
	if cache == nil {
		cache = &profileCache{}
	}
	if cache.UUID != "" {
		cache.Patches = "none"
		if hasPatches(cache.UUID) {
			cache.Patches = "known"
		}
	}
	if fs.JobCache, err = exists(v.system, "System/Library/xpc/launchd.plist"); err != nil {
		return failf(failUnsupportedForm, "system volume: %w", err)
	}
	for _, shell := range []string{"SpringBoard.app", "Carousel.app", "PineBoard.app", "BreadBoard.app", "Finder.app"} {
		if ok, err := exists(v.system, "System/Library/CoreServices/"+shell); err == nil && ok {
			fs.Shell = strings.TrimSuffix(shell, ".app")
		}
	}
	p.Filesystem, p.SharedCache = fs, cache
	if p.Archive != nil {
		p.Storage = estimateStorage(p)
	}
	p.evaluate(nil)
	return nil
}

// hasPatches says whether a cache's code patches (codePatches) were made for it.
func hasPatches(uuid string) bool {
	_, own := patchesByCache[uuid]
	return own || uuid == phoneCacheUUID || uuid == padCacheUUID
}

// evaluate decides the capabilities and the status from the profile, and from what has been
// recorded of the installed system's boots, where r is not nil.
func (p *firmwareProfile) evaluate(r *report) {
	var caps []capability
	add := func(id string, required bool, state capabilityState, format string, args ...any) {
		caps = append(caps, capability{id, required, state, fmt.Sprintf(format, args...)})
	}
	is := func(ok bool) capabilityState {
		if ok {
			return present
		}
		return missing
	}
	known := knownBuildOf(p)

	release, _, _ := strings.Cut(p.OS.Version, ".")
	n, err := strconv.Atoi(release)
	add("guest-components", true, is(err == nil && n >= oldestRelease), "iDroid's own programs inside the system need release %d or later", oldestRelease)

	_, panel := panels[p.Device.ProductType]
	hw := panel || p.Device.ProductType == phoneModel
	detail := "the device's panel and registry values are known"
	if !hw {
		detail = fmt.Sprintf("iDroid has no display and registry values for %s", p.Device.ProductType)
	}
	add("hardware-profile", true, is(hw), "%s", detail)

	if a := p.Archive; a != nil && a.Kind == "ipsw" {
		for _, m := range []struct {
			id string
			m  *profileMember
		}{{"system-image", a.System}, {"os-cryptex-image", a.OSCryptex}, {"app-cryptex-image", a.AppCryptex}} {
			if m.m == nil {
				continue // the firmware has none
			}
			state, why := present, m.m.Container+", "+m.m.Compression
			switch {
			case strings.HasPrefix(m.m.Compression, "unsupported"):
				state, why = missing, "ZIP compression method "+m.m.Compression
			case m.m.Container == "encrypted-dmg":
				state, why = missing, "an encrypted disk image, which iDroid does not decrypt"
			case m.m.Container == "unknown":
				state, why = missing, "neither an AEA archive nor an APFS disk image"
			}
			add(m.id, m.id != "app-cryptex-image", state, "%s", why)
		}
	}

	switch c := p.SharedCache; {
	case c == nil && known != nil:
		add("shared-cache", true, present, "as in the known build")
		add("code-patches", false, present, "as in the known build")
	case c == nil:
		add("shared-cache", true, unknown, "not looked at yet")
		add("code-patches", false, unknown, "not looked at yet")
	case c.Architecture == "":
		add("shared-cache", true, missing, "the firmware has no dyld shared cache where one is looked for")
	case c.Architecture != "arm64e":
		add("shared-cache", true, missing, "the shared cache is %s; ikernel maps arm64e", c.Architecture)
	default:
		ok := true
		for _, v := range c.SlideVersions {
			// An installed cache has been rebased, whatever its slide info said.
			ok = ok && (v == slideFormat || p.Installation != nil)
		}
		add("shared-cache", true, is(ok), "arm64e, %d files, slide info %v", c.Files, c.SlideVersions)
		if c.Patches == "known" {
			add("code-patches", false, present, "made for shared cache %s", c.UUID)
		} else {
			add("code-patches", false, missing, "none made for shared cache %s: it needs a phone with GPU rendering, and lacks iDroid's fixes to iOS's own code", c.UUID)
		}
	}

	switch f := p.Filesystem; {
	case f == nil && known != nil:
		add("launchd-jobs", true, present, "as in the known build")
	case f == nil:
		add("launchd-jobs", true, unknown, "not looked at yet")
	default:
		add("launchd-jobs", true, is(f.JobCache), "launchd's job cache, System/Library/xpc/launchd.plist")
	}

	darwin := darwinRelease(p.OS.Kernel)
	major, _, _ := strings.Cut(darwin, ".")
	switch {
	case known != nil || major == interfaceDarwin:
		add("kernel-interface", false, present, "Darwin %s, ikernel's own", interfaceDarwin)
	case major == "":
		add("kernel-interface", false, unknown, "the firmware's Darwin version is not known")
	default:
		add("kernel-interface", false, unknown, "Darwin %s; ikernel implements Darwin %s's interface", darwin, interfaceDarwin)
	}
	p.Capabilities = caps

	c := compatibility{Status: statusUntested, Installable: true, Reasons: []string{}}
	for _, k := range caps {
		if k.State == present {
			continue
		}
		c.Reasons = append(c.Reasons, k.ID+": "+k.Detail)
		if k.State == missing {
			if k.Required {
				c.Installable = false
			} else if c.Status == statusUntested {
				c.Status = statusPartial
			}
		}
	}
	reached, failed := r.outcome()
	switch {
	case !c.Installable:
		c.Status = statusUnsupported
	case failed != nil:
		c.Status = statusFailed
		c.Reasons = append(c.Reasons, string(failed.ID)+": "+failed.Detail)
	case known != nil:
		c.Status = known.status
	case reached && c.Status == statusUntested:
		// It has shown its Home Screen on this phone: more than untested, and no more than that.
		c.Status = statusExperimental
	}
	if known == nil && c.Installable {
		c.Reasons = append(c.Reasons, fmt.Sprintf("%s %s (%s) is not a build iDroid has been tested with", p.OS.Family, p.OS.Version, p.OS.Build))
	}
	p.Compatibility = c
}

// unsupported is the error of a firmware that cannot be installed, or nil.
func (p *firmwareProfile) unsupported() error {
	if p.Compatibility.Installable {
		return nil
	}
	code := failUnsupportedForm
	var why []string
	for _, c := range p.Capabilities {
		if c.Required && c.State == missing {
			why = append(why, c.ID+": "+c.Detail)
			if c.ID == "hardware-profile" {
				code = failUnsupportedDev
			}
		}
	}
	return failf(code, "%s %s (%s) for %s is not supported: %s", p.OS.Family, p.OS.Version, p.OS.Build,
		p.Device.ProductType, strings.Join(why, "; "))
}
