// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	apfs "github.com/blacktop/go-apfs"
	"github.com/blacktop/go-apfs/types"
	"github.com/blacktop/go-plist"
)

// Firmwares made up for these tests: their metadata's shape is an IPSW's, and nothing in them
// is Apple's. No name, size or build below is one iDroid knows, but where a test is about that.

type fakeID struct {
	product, board, variant, behavior string
	chip, boardID                     any
	members                           map[string]string
	build                             string
}

type fakeIPSW struct {
	version, build string
	products       []string
	ids            []fakeID
	files          map[string][]byte
	deflate        map[string]bool
	drop           []string // members the manifest names and the archive lacks
	restore        map[string]any
	extra          []string // names given twice
	manifest       []byte   // in place of the made one
}

const fakeKernel = "Darwin Kernel Version 27.4.1: Mon Jan  5 00:00:00 PST 2026; root:xnu-1.2.3~4/RELEASE_ARM64_T8110"

func treeOf(model, board string) []byte {
	return encodeDT(&dtNode{props: []dtProp{{name: "name", value: []byte("device-tree\x00")},
		{name: "model", value: []byte(model + "\x00")}, {name: "compatible", value: []byte(board + "\x00")},
		{name: "target-type", value: []byte("D27\x00")}}})
}

func apfsMark(s string) []byte {
	b := make([]byte, 4096)
	copy(b[32:], "NXSB")
	copy(b[64:], s)
	return b
}

// phone is a firmware of another build for the phone, with both cryptexes.
func fakePhone() *fakeIPSW {
	m := map[string]string{"OS": "images/a.dmg", "Cryptex1,SystemOS": "images/b.dmg", "Cryptex1,AppOS": "images/c.dmg",
		"DeviceTree": "Firmware/tree.im4p", "KernelCache": "kernel.bin"}
	return &fakeIPSW{version: "27.4", build: "24Z999", products: []string{phoneModel},
		ids: []fakeID{{product: phoneModel, board: "d27ap", variant: "Customer Erase Install (IPSW)", behavior: "Erase",
			chip: "0x8110", boardID: "0x18", members: m}},
		files: map[string][]byte{"images/a.dmg": apfsMark("system"), "images/b.dmg": apfsMark("os"), "images/c.dmg": apfsMark("app"),
			"Firmware/tree.im4p": treeOf(phoneModel, "D27AP"), "kernel.bin": []byte("%s Darwin Kernel Version %d\x00" + fakeKernel + "\x00tail")},
		restore: map[string]any{"ProductVersion": "27.4", "ProductBuildVersion": "24Z999"}}
}

func (f *fakeIPSW) bytes(t *testing.T) []byte {
	t.Helper()
	var ids []map[string]any
	for _, id := range f.ids {
		manifest := map[string]any{"RestoreRamDisk": map[string]any{"Info": map[string]any{"Path": "ramdisk.dmg"}}}
		for c, p := range id.members {
			manifest[c] = map[string]any{"Info": map[string]any{"Path": p}}
		}
		info := map[string]any{"DeviceClass": id.board, "Variant": id.variant, "RestoreBehavior": id.behavior}
		if id.build != "" {
			info["BuildNumber"] = id.build
		}
		e := map[string]any{"Info": info, "Manifest": manifest, "ApChipID": id.chip, "ApBoardID": id.boardID}
		if id.product != "" {
			e["Ap,ProductType"] = id.product
		}
		ids = append(ids, e)
	}
	marshal := func(v any) []byte {
		b, err := plist.Marshal(v, plist.XMLFormat)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	files := map[string][]byte{"BuildManifest.plist": f.manifest}
	if f.manifest == nil {
		files["BuildManifest.plist"] = marshal(map[string]any{"ProductVersion": f.version, "ProductBuildVersion": f.build,
			"SupportedProductTypes": f.products, "BuildIdentities": ids})
	}
	if f.restore != nil {
		files["Restore.plist"] = marshal(f.restore)
	}
	for n, b := range f.files {
		if !slices.Contains(f.drop, n) {
			files[n] = b
		}
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, n := range append(names, f.extra...) {
		method := zip.Store
		if f.deflate[n] {
			method = zip.Deflate
		}
		w, err := z.CreateHeader(&zip.FileHeader{Name: n, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(files[n]); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func (f *fakeIPSW) inspect(t *testing.T, product, board, variant string) (*inspection, error) {
	t.Helper()
	b := f.bytes(t)
	_, in, err := inspectIPSW(bytes.NewReader(b), int64(len(b)), product, board, variant)
	return in, err
}

func TestInspectUnknownBuild(t *testing.T) {
	in, err := fakePhone().inspect(t, phoneModel, "", "")
	if err != nil {
		t.Fatal(err)
	}
	p := in.Profiles[0]
	if p.OS != (profileOS{"iOS", "27.4", "24Z999", fakeKernel}) {
		t.Errorf("os %+v", p.OS)
	}
	if p.Device.BoardID != 0x18 || p.Device.ChipID != 0x8110 || p.Device.BoardConfig != "d27ap" {
		t.Errorf("device %+v", p.Device)
	}
	a := p.Archive
	if a.System.Path != "images/a.dmg" || a.OSCryptex.Path != "images/b.dmg" || a.AppCryptex.Path != "images/c.dmg" ||
		a.DeviceTree.Path != "Firmware/tree.im4p" || a.System.Container != "apfs" || a.System.Size != 4096 {
		t.Errorf("archive %+v", a)
	}
	if c := p.Compatibility; c.Status != statusUntested || !c.Installable {
		t.Errorf("an unknown build is %+v", c)
	}
	if p.Storage.Needed <= p.Storage.Unpacked || p.Storage.Exact {
		t.Errorf("storage %+v", p.Storage)
	}
	var back inspection
	b, _ := json.Marshal(in)
	if err := json.Unmarshal(b, &back); err != nil || back.Profiles[0].Schema != profileSchema {
		t.Errorf("JSON: %v", err)
	}
}

// Several identities: the customer's erase install is chosen wherever it is in the list.
func TestIdentityIsChosenNotFirst(t *testing.T) {
	f := fakePhone()
	good := f.ids[0]
	with := func(variant, behavior, system string) fakeID {
		id := good
		id.variant, id.behavior = variant, behavior
		id.members = map[string]string{"OS": system, "DeviceTree": "Firmware/tree.im4p"}
		f.files[system] = apfsMark(system)
		return id
	}
	f.ids = []fakeID{with("Research Customer Erase Install (IPSW)", "Erase", "research.dmg"),
		with("Recovery Customer Install", "", "recovery.dmg"),
		with("Customer Upgrade Install (IPSW)", "Update", "update.dmg"), good}
	in, err := f.inspect(t, phoneModel, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := in.Profiles[0].Archive.System.Path; got != "images/a.dmg" {
		t.Errorf("chose %s", got)
	}
	if in, err = f.inspect(t, phoneModel, "", "recovery customer install"); err != nil || in.Profiles[0].Archive.System.Path != "recovery.dmg" {
		t.Errorf("variant asked for: %v", err)
	}
	// Two erase installs that differ are not chosen between.
	f.ids = append(f.ids, with("Customer Erase Install (other)", "Erase", "other.dmg"))
	if _, err = f.inspect(t, phoneModel, "", ""); codeOf(err) != failAmbiguous {
		t.Errorf("ambiguous: %v", err)
	}
	// Nor is a research system taken because it is all there is.
	f.ids = f.ids[:1]
	if _, err = f.inspect(t, phoneModel, "", ""); codeOf(err) != failAmbiguous {
		t.Errorf("research only: %v", err)
	}
}

func TestInspectSeveralModels(t *testing.T) {
	f := fakePhone()
	f.products = []string{phoneModel, "iPhone14,8", "iPad14,1"}
	pad := f.ids[0]
	pad.product, pad.board = "", "j310ap" // the model is only in its device tree
	pad.members = map[string]string{"OS": "images/a.dmg", "DeviceTree": "Firmware/pad.im4p"}
	other := f.ids[0]
	other.product, other.board = "iPhone14,8", "d28ap"
	f.files["Firmware/pad.im4p"] = treeOf("iPad14,1", "J310AP")
	f.ids = append(f.ids, pad, other)
	in, err := f.inspect(t, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*firmwareProfile{}
	for _, p := range in.Profiles {
		got[p.Device.ProductType] = p
	}
	if len(got) != 3 || got["iPad14,1"].OS.Family != "iPadOS" || got["iPad14,1"].Archive.OSCryptex != nil {
		t.Errorf("profiles %v, problems %v", got, in.Problems)
	}
	if c := got["iPhone14,8"].Compatibility; c.Status != statusUnsupported || c.Installable {
		t.Errorf("a model without a hardware profile is %+v", c)
	}
	if _, err := f.inspect(t, "iPhone99,1", "", ""); codeOf(err) != failUnsupportedDev {
		t.Errorf("a model the firmware is not for: %v", err)
	}
	// One model, two boards.
	twin := f.ids[0]
	twin.board = "d27map"
	f.ids = append(f.ids, twin)
	if _, err := f.inspect(t, phoneModel, "", ""); codeOf(err) != failAmbiguous {
		t.Errorf("two boards: %v", err)
	}
	if _, err := f.inspect(t, phoneModel, "d27map", ""); err != nil {
		t.Errorf("the board asked for: %v", err)
	}
}

func TestInspectOptionalAndRequiredMembers(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(f *fakeIPSW)
		want   failureCode // "" where it is still a profile
	}{
		{"no cryptexes", func(f *fakeIPSW) {
			delete(f.ids[0].members, "Cryptex1,SystemOS")
			delete(f.ids[0].members, "Cryptex1,AppOS")
		}, ""},
		{"app cryptex not in the archive", func(f *fakeIPSW) { f.drop = []string{"images/c.dmg"} }, ""},
		{"kernel not in the archive", func(f *fakeIPSW) { f.drop = []string{"kernel.bin"} }, ""},
		{"no Restore.plist", func(f *fakeIPSW) { f.restore = nil }, ""},
		{"OS cryptex not in the archive", func(f *fakeIPSW) { f.drop = []string{"images/b.dmg"} }, failMissingMember},
		{"system not in the archive", func(f *fakeIPSW) { f.drop = []string{"images/a.dmg"} }, failMissingMember},
		{"system not in the manifest", func(f *fakeIPSW) { delete(f.ids[0].members, "OS") }, failMissingMember},
		{"tree not in the manifest", func(f *fakeIPSW) { delete(f.ids[0].members, "DeviceTree") }, failMissingMember},
		{"twice in the archive", func(f *fakeIPSW) { f.extra = []string{"images/a.dmg"} }, failInvalidArchive},
		{"out of the archive", func(f *fakeIPSW) { f.ids[0].members["OS"] = "../../a.dmg" }, failUnsafePath},
		{"absolute", func(f *fakeIPSW) { f.ids[0].members["DeviceTree"] = "/etc/passwd" }, failUnsafePath},
		{"another build in an identity", func(f *fakeIPSW) { f.ids[0].build = "24Z1" }, failInconsistent},
		{"another build in Restore.plist", func(f *fakeIPSW) { f.restore["ProductBuildVersion"] = "24Z1" }, failInconsistent},
		{"not a property list", func(f *fakeIPSW) { f.manifest = []byte("<plist><dict><key>") }, failMetadata},
		{"a binary one cut short", func(f *fakeIPSW) { f.manifest = []byte("bplist00\xd1\x01") }, failMetadata},
		{"another type", func(f *fakeIPSW) {
			f.manifest = []byte(`<plist version="1.0"><dict><key>BuildIdentities</key><string>x</string></dict></plist>`)
		}, failMetadata},
		{"no identities", func(f *fakeIPSW) { f.ids = nil }, failMetadata},
		{"too large", func(f *fakeIPSW) {
			f.manifest = make([]byte, maxManifestBytes+1)
			f.deflate = map[string]bool{"BuildManifest.plist": true}
		}, failOversized},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakePhone()
			c.change(f)
			in, err := f.inspect(t, phoneModel, "", "")
			if c.want != "" {
				if err == nil || codeOf(err) != c.want {
					t.Errorf("%v (%s), want %s", err, codeOf(err), c.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p := in.Profiles[0]; !p.Compatibility.Installable {
				t.Errorf("%+v", p.Compatibility)
			}
		})
	}
}

func TestInspectNotAnArchive(t *testing.T) {
	whole := fakePhone().bytes(t)
	for name, b := range map[string][]byte{"empty": {}, "text": []byte("hello"), "cut short": whole[:len(whole)/2]} {
		if _, _, err := inspectIPSW(bytes.NewReader(b), int64(len(b)), "", "", ""); codeOf(err) != failInvalidArchive {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestImageContainers(t *testing.T) {
	for want, head := range map[string]string{"aea": "AEA1", "encrypted-dmg": "encrcdsa", "unknown": "what"} {
		f := fakePhone()
		f.files["images/a.dmg"] = append([]byte(head), make([]byte, 600)...)
		in, err := f.inspect(t, phoneModel, "", "")
		if err != nil {
			t.Fatal(err)
		}
		p := in.Profiles[0]
		if p.Archive.System.Container != want || p.Compatibility.Installable != (want == "aea") {
			t.Errorf("%s: %s, %+v", want, p.Archive.System.Container, p.Compatibility)
		}
	}
}

func TestDarwinRelease(t *testing.T) {
	for v, want := range map[string]string{
		fakeKernel: "27.4.1", "": "", "Darwin Kernel Version ": "", darwinPrefix + "27.2: x": "", darwinPrefix + "a.b.c: x": "",
		darwinPrefix + "27.2.0": "", darwinPrefix + "27.2.0: x\nmachine=y": "", darwinPrefix + "027.2.0: x": "",
	} {
		if got := darwinRelease(v); got != want {
			t.Errorf("%q: %q, want %q", v, got, want)
		}
	}
}

// Volumes ------------------------------------------------------------------------------

func fakeCache(uuid string, slide uint32) []byte {
	b := make([]byte, 0x8000)
	copy(b, "dyld_v1  arm64e")
	id, _ := hex.DecodeString(uuid)
	copy(b[0x58:], id)
	put := binary.LittleEndian.PutUint32
	put(b[0x10:], 0x300)
	put(b[0x14:], 1)
	le.PutUint64(b[0x300:], 0x180000000)
	le.PutUint64(b[0x308:], 0x4000)
	le.PutUint64(b[0x310:], 0x4000)
	put(b[0x31C:], 3)
	put(b[0x138:], 0x400)
	put(b[0x13c:], 1)
	le.PutUint64(b[0x400:], 0x180000000)
	le.PutUint64(b[0x408:], 0x4000)
	le.PutUint64(b[0x410:], 0x4000)
	le.PutUint64(b[0x418:], 0x600) // slide info
	le.PutUint64(b[0x420:], 0x100)
	put(b[0x434:], 3)
	put(b[0x600:], slide)
	put(b[0x604:], 0x4000)
	put(b[0x608:], 1)
	le.PutUint64(b[0x610:], 0x180000000)
	le.PutUint16(b[0x618:], 0x10)
	// Two chained pointers: a signed one, then a plain one with a high byte.
	if slide == 5 {
		le.PutUint64(b[0x4010:], 1<<63|2<<52|0x1234)
		le.PutUint64(b[0x4020:], 0xAB<<34|0x5678)
	}
	return b
}

const strangeUUID = "0123456789abcdef0123456789abcdef"

// volumes are the directories that stand for a fake phone's images.
type volumes struct{ system, cryptex, app string }

func fakeVolumes(t *testing.T, build string, slide uint32) *volumes {
	t.Helper()
	v := &volumes{t.TempDir(), t.TempDir(), t.TempDir()}
	put := func(dir, name string, b []byte) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pl := func(dir, name string, x any) {
		b, err := plist.Marshal(x, plist.BinaryFormat)
		if err != nil {
			t.Fatal(err)
		}
		put(dir, name, b)
	}
	pl(v.system, systemVersionFile, map[string]any{"ProductName": "iPhone OS", "ProductVersion": "27.4", "ProductBuildVersion": build})
	pl(v.system, "System/Library/xpc/launchd.plist", map[string]any{"LaunchDaemons": map[string]any{
		"/System/Library/LaunchDaemons/org.example.plist": map[string]any{"Label": "org.example"}}})
	put(v.system, "sbin/launchd", []byte("launchd"))
	put(v.system, "private/var/x", nil)
	put(v.system, "System/Library/CoreServices/SpringBoard.app/Info.plist", nil)
	if err := os.MkdirAll(filepath.Join(v.system, "System/Cryptexes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../private/preboot/Cryptexes/OS", filepath.Join(v.system, "System/Cryptexes/OS")); err != nil {
		t.Fatal(err)
	}
	put(v.cryptex, iosCacheDir+"/dyld_shared_cache_arm64e", fakeCache(strangeUUID, slide))
	put(v.cryptex, iosCacheDir+"/dyld_shared_cache_arm64e.01", fakeCache(strangeUUID, slide))
	put(v.app, "System/Library/safari", []byte("app"))
	return v
}

// mount makes the images of a fake phone's IPSW these directories, for as long as the test.
func (v *volumes) mount(t *testing.T) {
	oldView, oldUnpack := view, unpack
	t.Cleanup(func() { view, unpack = oldView, oldUnpack })
	dirOf := func(im *image) string {
		head := make([]byte, 80)
		if _, err := im.source.ReadAt(head, 0); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		return map[string]string{"system": v.system, "os": v.cryptex, "app": v.app}[cstr(head[64:])]
	}
	view = func(im *image) (volumeView, error) { return dirView{dirOf(im)}, nil }
	unpack = func(im *image, _, dest string, opts extractOptions, _ func(files, bytes int64)) error {
		from := dirOf(im)
		if out, err := exec.Command("cp", "-a", from+"/.", dest).CombinedOutput(); err != nil {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			if out, err = exec.Command("cp", "-a", from+"/.", dest).CombinedOutput(); err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
		}
		return filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() && opts.afterWrite != nil {
				return opts.afterWrite(p)
			}
			return err
		})
	}
}

func fakeIkernel(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "ikernel")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nprintf NXSB | dd of=disks/disk0s1 bs=1 seek=32 conv=notrunc 2>/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// installLocal runs install on an IPSW as the app and Docker do, on standard input.
func installLocal(t *testing.T, ipsw []byte, root string, more ...string) error {
	t.Helper()
	p := filepath.Join(t.TempDir(), "any name.ipsw")
	if err := os.WriteFile(p, ipsw, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	os.Stdin = f
	return install(append([]string{"-local-ipsw", "-firmware", t.TempDir(), "-root", root, "-ikernel", fakeIkernel(t)}, more...))
}

func TestInstallUnknownBuild(t *testing.T) {
	for _, slide := range []uint32{5} {
		t.Run(fmt.Sprintf("slide info v%d", slide), func(t *testing.T) {
			fakeVolumes(t, "24Z999", slide).mount(t)
			f := fakePhone()
			f.deflate = map[string]bool{"images/a.dmg": true} // inflated first
			root := filepath.Join(t.TempDir(), "root")
			reportTo := filepath.Join(t.TempDir(), "report.json")
			if err := installLocal(t, f.bytes(t), root, "-report", reportTo); err != nil {
				t.Fatal(err)
			}
			cache, err := os.ReadFile(filepath.Join(root, "private/preboot/Cryptexes/OS", iosCacheDir, mainCacheFile))
			if err != nil {
				t.Fatal(err)
			}
			if a, b := le.Uint64(cache[0x4010:]), le.Uint64(cache[0x4020:]); a != 0x180001234 || b != 0xAB00000180005678 {
				t.Errorf("rebased to %#x and %#x", a, b)
			}
			// ikernel is told the firmware's own version, and not the phone's it knows.
			id := readIdentity(root)
			if id["machine"] != phoneModel || id["os_version"] != "27.4" || id["os_build"] != "24Z999" ||
				id["kern_version"] != fakeKernel || id["panel_width"] != "1170" {
				t.Errorf("identity %v", id)
			}
			if !phoneRoot(root) {
				t.Error("not taken for a phone's root")
			}
			p, err := loadProfile(root)
			if err != nil {
				t.Fatal(err)
			}
			if p.SharedCache.UUID != strangeUUID || !p.SharedCache.OnCryptex || p.SharedCache.Files != 2 ||
				p.Filesystem.Shell != "SpringBoard" || p.Installation.Source != "ipsw" {
				t.Errorf("profile %+v %+v", p.SharedCache, p.Filesystem)
			}
			if p.Compatibility.Status != statusPartial {
				t.Errorf("status %+v", p.Compatibility)
			}
			if b, err := os.ReadFile(filepath.Join(root, "private/preboot/Cryptexes/App/System/Library/safari")); err != nil || string(b) != "app" {
				t.Errorf("app cryptex: %v", err)
			}
			if at, err := os.Readlink(filepath.Join(root, "System/Cryptexes/App")); err != nil || at != "../../private/preboot/Cryptexes/App" {
				t.Errorf("System/Cryptexes/App: %q %v", at, err)
			}
			var r report
			b, err := os.ReadFile(reportTo)
			if err != nil || json.Unmarshal(b, &r) != nil {
				t.Fatal(err)
			}
			for _, m := range r.Milestones {
				want := msReached
				if slices.Index(milestones, m.ID) > slices.Index(milestones, msInstalled) {
					want = msPending // an install says nothing of a boot
				}
				if m.State != want {
					t.Errorf("%s is %s", m.ID, m.State)
				}
			}
			// The boot's step finds nothing to do, and does not fail on a cache it has no patches for.
			if err := refreshCachePatches(root); err != nil {
				t.Error(err)
			}
			if changed, err := refreshIdentity(root); changed || err != nil {
				t.Errorf("identity made again: %v %v", changed, err)
			}
		})
	}
}

// What cannot be installed is refused before the working root is touched, and says why.
func TestInstallRefusedLeavesRoot(t *testing.T) {
	working := func(t *testing.T) string {
		root := filepath.Join(t.TempDir(), "root")
		for _, f := range []string{".system-volume", "private/var/.data-volume", "private/var/photo"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, f), []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	for _, c := range []struct {
		name   string
		slide  uint32
		build  string
		change func(f *fakeIPSW, v *volumes)
		want   failureCode
		stage  milestoneID
	}{
		{"slide info of another kind", 9, "24Z999", nil, failUnsupportedForm, msFilesystem},
		{"a system of another build", 5, "24Z1", nil, failInconsistent, msFilesystem},
		{"no launchd job cache", 5, "24Z999", func(_ *fakeIPSW, v *volumes) {
			os.Remove(filepath.Join(v.system, "System/Library/xpc/launchd.plist"))
		}, failUnsupportedForm, msFilesystem},
		{"arm64 cache", 5, "24Z999", func(_ *fakeIPSW, v *volumes) {
			d := filepath.Join(v.cryptex, iosCacheDir)
			os.Remove(filepath.Join(d, mainCacheFile+".01"))
			os.Rename(filepath.Join(d, mainCacheFile), filepath.Join(d, "dyld_shared_cache_arm64"))
		}, failUnsupportedForm, msFilesystem},
		{"another model's tree", 5, "24Z999", func(f *fakeIPSW, _ *volumes) {
			f.files["Firmware/tree.im4p"] = treeOf("iPhone15,2", "D73AP")
		}, failInconsistent, msFilesystem},
		{"encrypted image", 5, "24Z999", func(f *fakeIPSW, _ *volumes) {
			copy(f.files["images/a.dmg"], "encrcdsa")
		}, failUnsupportedForm, msHardware},
		// It fails when it is unpacked: the working root is back.
		{"unpacking fails", 5, "24Z999", func(_ *fakeIPSW, v *volumes) {
			d := filepath.Join(v.cryptex, iosCacheDir, mainCacheFile+".01")
			b, _ := os.ReadFile(d)
			le.PutUint16(b[0x618:], 0x3FFC) // a chain that starts past the mapping's end
			os.WriteFile(d, b, 0o644)
		}, failOther, msPreparation},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, v := fakePhone(), fakeVolumes(t, c.build, c.slide)
			if c.change != nil {
				c.change(f, v)
			}
			v.mount(t)
			root, reportTo := working(t), filepath.Join(t.TempDir(), "report.json")
			err := installLocal(t, f.bytes(t), root, "-report", reportTo)
			if err == nil || codeOf(err) != c.want {
				t.Errorf("%v (%s), want %s", err, codeOf(err), c.want)
			}
			if b, err := os.ReadFile(filepath.Join(root, "private/var/photo")); err != nil || string(b) != "mine" || !installed(root) {
				t.Errorf("the working root: %v", err)
			}
			if left, _ := filepath.Glob(root + ".*"); len(left) != 0 {
				t.Errorf("left %v", left)
			}
			var r report
			b, rerr := os.ReadFile(reportTo)
			if rerr != nil || json.Unmarshal(b, &r) != nil {
				t.Fatal(rerr)
			}
			if r.Failure == nil || r.Failure.Code != c.want || r.Failure.Stage != c.stage || r.Failure.Message == "" {
				t.Errorf("failure %+v, want %s at %s", r.Failure, c.want, c.stage)
			}
		})
	}
}

// A replaced root is the old one until the new one is complete, whenever fwprep is killed.
func TestRootSwap(t *testing.T) {
	put := func(root, name, who string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(who), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(root string) { put(root, ".system-volume", ""); put(root, "private/var/.data-volume", "") }
	begin := func(root string) *rootSwap {
		t.Helper()
		s, err := beginRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	root := workingRoot(t)
	before := treeOfFiles(t, root)

	begin(root) // and killed, with some of the new one there
	put(root, "half", "new")
	s := begin(root)
	if err := s.rollback(); err != nil || treeOfFiles(t, root) != before {
		t.Fatalf("not the old root: %v\n%s", err, treeOfFiles(t, root))
	}
	// Killed before there was a new directory at all.
	s = begin(root)
	os.RemoveAll(root)
	if err := begin(root).rollback(); err != nil || treeOfFiles(t, root) != before {
		t.Fatalf("not the old root: %v", err)
	}
	// Killed once the new one was complete, before the old one was gone, and in the middle of
	// deleting it: the new one stands.
	s = begin(root)
	put(root, "who", "new")
	finish(root)
	if err := s.complete(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(s.previous, "sbin"))
	os.Remove(filepath.Join(s.previous, ".system-volume"))
	s = begin(root)
	if err := s.rollback(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "who")); string(b) != "new" || !installed(root) {
		t.Errorf("the new root is %q", b)
	}
	if left, _ := filepath.Glob(root + ".*"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A directory with a backup's name is somebody's until an install's token says otherwise.
func TestUnrelatedBackupIsKept(t *testing.T) {
	for name, make := range map[string]func(root, previous string) error{
		"complete root": func(root, previous string) error { return nil },
		"complete root, another install's backup": func(root, previous string) error {
			return errors.Join(writeMark(root, replacesMark, "one"), writeMark(previous, replacedMark, "another"))
		},
		"complete root that says nothing, a marked backup": func(root, previous string) error {
			return writeMark(previous, replacedMark, "one")
		},
		"unfinished root": func(root, previous string) error { return writeMark(root, unfinishedMark, "one") },
		"unfinished root, another install's backup": func(root, previous string) error {
			return errors.Join(writeMark(root, unfinishedMark, "one"), writeMark(previous, replacedMark, "another"))
		},
		"no root": func(root, previous string) error { return os.RemoveAll(root) },
	} {
		t.Run(name, func(t *testing.T) {
			fakeVolumes(t, "24Z999", 5).mount(t)
			root := workingRoot(t)
			previous := root + ".previous"
			if err := os.MkdirAll(previous, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(previous, "sentinel"), []byte("precious"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := make(root, previous); err != nil {
				t.Fatal(err)
			}
			before := treeOfFiles(t, filepath.Dir(root))
			err := installLocal(t, fakePhone().bytes(t), root)
			if codeOf(err) != failUnknownRoot || !strings.Contains(err.Error(), previous) {
				t.Errorf("%v (%s)", err, codeOf(err))
			}
			if after := treeOfFiles(t, filepath.Dir(root)); after != before {
				t.Errorf("it was\n%s\nand is\n%s", before, after)
			}
		})
	}
}

// Cancelled while files are written, by the real extraction: when install returns nothing writes
// any more, the old root is as it was, and the failure is reported once.
func TestInstallCancelled(t *testing.T) {
	v := fakeVolumes(t, "24Z999", 5)
	v.mount(t)
	root, reportTo := workingRoot(t), filepath.Join(t.TempDir(), "report.json")
	before := treeOfFiles(t, root)
	var written atomic.Int64
	var writers atomic.Int32
	unpack = func(im *image, _, dest string, opts extractOptions, _ func(files, bytes int64)) error {
		// Many files of many blocks, the signal sent from among them.
		e := &extractor{extractOptions: opts, first: map[uint64]*fileTarget{}}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		for i := range 8 {
			wg.Go(func() {
				writers.Add(1)
				defer writers.Add(-1)
				errs <- e.file(endlessVolume{&written}, make([]byte, 1<<10), 1, filepath.Join(dest, fmt.Sprint("f", i)))
			})
		}
		for written.Load() < 1<<20 {
			time.Sleep(time.Millisecond)
		}
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		wg.Wait()
		return <-errs
	}
	err := installLocal(t, fakePhone().bytes(t), root, "-report", reportTo)
	if codeOf(err) != failCancelled {
		t.Fatalf("%v (%s)", err, codeOf(err))
	}
	if n := writers.Load(); n != 0 {
		t.Errorf("%d writers go on", n)
	}
	time.Sleep(20 * time.Millisecond)
	if after := treeOfFiles(t, root); after != before {
		t.Errorf("the old root was\n%s\nand is\n%s", before, after)
	}
	if left, _ := filepath.Glob(root + ".*"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	var r report
	b, rerr := os.ReadFile(reportTo)
	if rerr != nil || json.Unmarshal(b, &r) != nil || r.Failure == nil || r.Failure.Code != failCancelled || r.Failure.Step != "system" {
		t.Errorf("report %s", b)
	}
}

// endlessVolume has one file far larger than any test writes.
type endlessVolume struct{ written *atomic.Int64 }

func (v endlessVolume) ReadDirID(uint64) ([]apfs.Entry, error) { return nil, nil }
func (v endlessVolume) Readlink(uint64) (string, error)        { return "", nil }
func (v endlessVolume) OpenFileID(uint64) (*apfs.File, error) {
	return &apfs.File{ReaderAt: v, Size: 1 << 40, Mode: 0o644}, nil
}
func (v endlessVolume) ReadAt(p []byte, _ int64) (int, error) {
	v.written.Add(int64(len(p)))
	return len(p), nil
}

// manyFiles is a volume of one directory with more files than the workers' queue has room for.
type manyFiles struct {
	files int
	size  int64
	opens *atomic.Int64
	at    func(n int64) // called at each file opened
}

func (v manyFiles) ReadDirID(id uint64) ([]apfs.Entry, error) {
	var out []apfs.Entry
	for i := range v.files {
		out = append(out, apfs.Entry{Name: fmt.Sprintf("f%05d", i), ID: uint64(100 + i), Type: uint16(types.DT_REG)})
	}
	return out, nil
}
func (v manyFiles) Readlink(uint64) (string, error) { return "", nil }
func (v manyFiles) OpenFileID(id uint64) (*apfs.File, error) {
	if v.at != nil {
		v.at(v.opens.Add(1))
	}
	return &apfs.File{ReaderAt: bytes.NewReader(bytes.Repeat([]byte{byte(id)}, int(v.size))), Size: v.size, Mode: 0o644}, nil
}

// The real workers: everything queued is written when the walk ends first, and once cancelled
// none of them writes after extractVolume has returned, also while the walk waits for the queue.
func TestExtractVolume(t *testing.T) {
	count := func(dir string) (n int, bytes int64) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			n, bytes = n+1, bytes+info.Size()
		}
		return
	}
	const files, size = 9000, 100
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	v := manyFiles{files: files, size: size}
	open := func() (volumeReader, error) { return v, nil }
	dir := t.TempDir()
	if err := extractVolume(v, open, 2, dir, extractOptions{cancel: ctx}, nil); err != nil {
		t.Fatal(err)
	}
	if n, b := count(dir); n != files || b != files*size {
		t.Errorf("%d files of %d bytes, want %d of %d", n, b, files, files*size)
	}

	why := errors.New("stop")
	v.opens = new(atomic.Int64)
	v.at = func(n int64) {
		if n == 50 {
			cancel(why)
		}
	}
	dir = t.TempDir()
	if err := extractVolume(v, open, 2, dir, extractOptions{cancel: ctx}, nil); !errors.Is(err, why) {
		t.Errorf("cancelled: %v", err)
	}
	n, b := count(dir)
	if n >= files {
		t.Error("it went on to the end")
	}
	time.Sleep(50 * time.Millisecond)
	if n2, b2 := count(dir); n2 != n || b2 != b {
		t.Errorf("%d files and %d bytes became %d and %d after it returned", n, b, n2, b2)
	}
}

func workingRoot(t *testing.T) string {
	root := filepath.Join(t.TempDir(), "root")
	for _, f := range []string{".system-volume", "private/var/.data-volume", "private/var/photo", "sbin/launchd"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func treeOfFiles(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		var b []byte
		if info.Mode().IsRegular() {
			b, err = os.ReadFile(p)
		}
		rel, _ := filepath.Rel(root, p)
		fmt.Fprintf(&out, "%s %v %q\n", rel, info.Mode(), b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// A directory with files is deleted only where an unfinished install marked it: a system that
// lost one of the files that say it is complete keeps its data.
func TestUnrecognizedRootIsKept(t *testing.T) {
	for _, lost := range [][]string{{".system-volume"}, {"private/var/.data-volume"}, {".system-volume", "private/var/.data-volume"}} {
		t.Run(strings.Join(lost, " "), func(t *testing.T) {
			fakeVolumes(t, "24Z999", 5).mount(t)
			root := workingRoot(t)
			for _, f := range lost {
				if err := os.Remove(filepath.Join(root, f)); err != nil {
					t.Fatal(err)
				}
			}
			before := treeOfFiles(t, root)
			err := installLocal(t, fakePhone().bytes(t), root)
			if codeOf(err) != failUnknownRoot || !strings.Contains(err.Error(), root) {
				t.Errorf("%v (%s)", err, codeOf(err))
			}
			// Nor where a killed install's previous root would take its place.
			if err := os.Rename(workingRoot(t), root+".previous"); err != nil {
				t.Fatal(err)
			}
			if _, err := beginRoot(root); codeOf(err) != failUnknownRoot {
				t.Errorf("beside a previous root: %v", err)
			}
			if after := treeOfFiles(t, root); after != before {
				t.Errorf("it was\n%s\nand is\n%s", before, after)
			}
			if !installed(root + ".previous") {
				t.Error("the previous root is lost")
			}
		})
	}
	// What an install left is started over, and an empty directory is no obstacle.
	for _, name := range []string{unfinishedMark, ""} {
		fakeVolumes(t, "24Z999", 5).mount(t)
		root := filepath.Join(t.TempDir(), "root")
		os.MkdirAll(root, 0o755)
		if name != "" {
			os.WriteFile(filepath.Join(root, name), nil, 0o600)
			os.WriteFile(filepath.Join(root, "half"), nil, 0o600)
		}
		if err := installLocal(t, fakePhone().bytes(t), root); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(root, "half")); err == nil || !installed(root) {
			t.Error("not started over")
		}
	}
}

// The file is opened again after the user has confirmed what it was: another one behind the same
// name is refused before anything is written.
func TestInstallOnlyTheConfirmedFirmware(t *testing.T) {
	expect := func(f *fakeIPSW) string {
		in, err := f.inspect(t, "", "", "") // as the app inspects: every device
		if err != nil {
			t.Fatal(err)
		}
		return in.Profiles[0].Archive.Fingerprint
	}
	want := expect(fakePhone())
	for name, change := range map[string]func(f *fakeIPSW) string{
		"another build": func(f *fakeIPSW) string {
			f.build, f.restore = "24Z1000", nil
			return "24Z1000"
		},
		"another image": func(f *fakeIPSW) string { f.files["images/a.dmg"] = apfsMark("system, changed"); return "24Z999" },
		"another identity": func(f *fakeIPSW) string {
			f.ids = append([]fakeID{{product: "iPhone99,1", board: "x", chip: "0x1", boardID: "0x1", members: f.ids[0].members}}, f.ids...)
			return "24Z999"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakePhone()
			build := change(f)
			fakeVolumes(t, build, 5).mount(t)
			root := workingRoot(t)
			before := treeOfFiles(t, root)
			err := installLocal(t, f.bytes(t), root, "-board", "d27ap", "-expect", want)
			if codeOf(err) != failChanged || !strings.Contains(err.Error(), build) {
				t.Errorf("%v (%s)", err, codeOf(err))
			}
			if treeOfFiles(t, root) != before {
				t.Error("the working root changed")
			}
		})
	}
	fakeVolumes(t, "24Z999", 5).mount(t)
	if err := installLocal(t, fakePhone().bytes(t), filepath.Join(t.TempDir(), "root"), "-board", "d27ap", "-expect", want); err != nil {
		t.Errorf("the confirmed one: %v", err)
	}
}

// Releases before 27 are out of iDroid's scope; those after are judged by what they have.
func TestOldestRelease(t *testing.T) {
	for version, want := range map[string]bool{"26.9": false, "18.7": false, "27.0": true, "27.9.1": true, "28.0": true, "x": false} {
		f := fakePhone()
		f.version, f.restore = version, nil
		in, err := f.inspect(t, phoneModel, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if c := in.Profiles[0].Compatibility; c.Installable != want || c.Status == statusVerified {
			t.Errorf("%s: %+v", version, c)
		}
	}
}

// An update has no metadata to go by: the catalog's is known by its size, any other refused.
func TestInspectUpdate(t *testing.T) {
	size := firmwares[tvDevice].otaSize
	head := bytes.NewReader(append([]byte("AEA1"), make([]byte, 2<<20)...))
	p, err := inspectOTA(head, size)
	if err != nil || p.Device.ProductType != tvDevice || !p.Compatibility.Installable || p.Compatibility.Status != statusExperimental {
		t.Errorf("%+v %v", p, err)
	}
	if _, err := inspectOTA(head, size-1); codeOf(err) != failUnsupportedForm {
		t.Errorf("another update: %v", err)
	}
}

func TestStorageIsCheckedFirst(t *testing.T) {
	p := &firmwareProfile{Storage: &profileStorage{Unpacked: 1 << 62}}
	if err := roomFor(p, t.TempDir()); codeOf(err) != failStorage {
		t.Errorf("%v", err)
	}
	if err := roomFor(&firmwareProfile{Storage: &profileStorage{Unpacked: 1}}, t.TempDir()); err != nil {
		t.Error(err)
	}
}

// The estimate for the firmwares that were measured is not under what they took.
func TestStorageEstimateCoversKnownFirmwares(t *testing.T) {
	for device, k := range knownBuilds {
		f := firmwares[device]
		if f.ota != "" {
			continue
		}
		p := &firmwareProfile{Device: profileDevice{ProductType: device}, Archive: &profileArchive{Kind: "ipsw",
			System: &profileMember{Size: f.systemSize, Compression: "stored"}, OSCryptex: &profileMember{Size: f.cryptexSize, Compression: "stored"}}}
		if s := estimateStorage(p); s.Unpacked < k.unpacked || s.Unpacked > k.unpacked*2 {
			t.Errorf("%s: %d, took %d", device, s.Unpacked, k.unpacked)
		}
	}
	for device := range firmwares {
		if knownBuilds[device].build == "" {
			t.Errorf("%s is in the catalog and has no known build", device)
		}
	}
}

// Known firmwares are the only ones verified, and only with the shared cache they are known by.
func TestStatus(t *testing.T) {
	k := knownBuilds[phoneModel]
	p := &firmwareProfile{OS: profileOS{"iOS", k.version, k.build, ""}, Device: profileDevice{ProductType: phoneModel}}
	at := func(r *report) status { p.evaluate(r); return p.Compatibility.Status }
	if s := at(nil); s != statusVerified {
		t.Errorf("the phone's known build is %s", s)
	}
	r := newReport()
	r.set(msLaunchd, msFailed, "it ended")
	if s := at(r); s != statusFailed {
		t.Errorf("after a failed boot: %s", s)
	}
	r.beginBoot()
	if s := at(r); s != statusVerified {
		t.Errorf("as the next boot begins: %s", s)
	}
	p.SharedCache = &profileCache{Architecture: "arm64e", UUID: strangeUUID, Patches: "none"}
	p.Filesystem = &profileVolumes{JobCache: true}
	if s := at(nil); s == statusVerified {
		t.Error("another shared cache is verified")
	}
	p.OS.Build, p.SharedCache.Patches = "27Z1", "known"
	r = newReport()
	if s := at(r); s != statusUntested {
		t.Errorf("a new build: %s", s)
	}
	r.set(msHome, msReached, "")
	if s := at(r); s != statusExperimental {
		t.Errorf("a new build that showed its Home Screen: %s", s)
	}
}

// Roots of before there were profiles, and profiles of other schemas.
func TestProfileMigration(t *testing.T) {
	v := fakeVolumes(t, "24B156", 5)
	root := v.system // an iPhone's, with neither identity nor tree
	p, err := ensureProfile(root)
	if err != nil {
		t.Fatal(err)
	}
	if p.Device.ProductType != phoneModel || p.OS.Build != "24B156" || p.Installation.Source != "migrated" {
		t.Errorf("%+v", p)
	}
	if err := os.WriteFile(profilePath(root), []byte(`{"schema":0,"product":"old"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, err = ensureProfile(root); err != nil || p.Schema != profileSchema {
		t.Errorf("older schema: %v", err)
	}
	newer := fmt.Sprintf(`{"schema":%d,"os":{}}`, profileSchema+1)
	if err := os.WriteFile(profilePath(root), []byte(newer), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = ensureProfile(root); !errors.Is(err, errProfileNewer) {
		t.Errorf("newer schema: %v", err)
	}
	if b, _ := os.ReadFile(profilePath(root)); string(b) != newer {
		t.Error("a newer iDroid's profile was written over")
	}
	if err := os.WriteFile(profilePath(root), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = ensureProfile(root); err != nil {
		t.Errorf("damaged: %v", err)
	}
}

// A phone's root of another build, from before its identity was written.
func TestRefreshIdentity(t *testing.T) {
	for build, want := range map[string]bool{"24B156": false, "24Z999": true} {
		root := fakeVolumes(t, build, 5).system
		if err := os.MkdirAll(filepath.Join(root, registryDir), 0o755); err != nil {
			t.Fatal(err)
		}
		changed, err := refreshIdentity(root)
		if err != nil || changed != want {
			t.Errorf("%s: %v %v", build, changed, err)
		}
		if id := readIdentity(root); want && (id["os_build"] != build || id["board"] != "D27AP") || !want && len(id) != 0 {
			t.Errorf("%s: %v", build, id)
		}
	}
}

func TestReportKeepsMilestones(t *testing.T) {
	root := fakeVolumes(t, "24Z999", 5).system
	if err := os.MkdirAll(filepath.Join(root, registryDir), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReport()
	r.set(msInstalled, msReached, "")
	r.set(msKernel, msReached, "")
	if err := r.write(reportPath(root)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReport(root)
	if err != nil || len(r.Milestones) != 2 {
		t.Fatalf("%v %+v", err, r)
	}
	r.beginBoot()
	if len(r.Milestones) != 1 || r.Milestones[0].ID != msInstalled {
		t.Errorf("a new boot keeps %+v", r.Milestones)
	}
	if err := os.WriteFile(reportPath(root), []byte("\x00\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err = loadReport(root); err != nil || len(r.Milestones) != 0 {
		t.Errorf("damaged: %v %+v", err, r)
	}
}

// The code patches fit another cache only where all of them do.
func TestPatchesFit(t *testing.T) {
	patches := []codePatch{{addr: 0x180000000, expect: []uint32{1}, words: []uint32{2}}, {addr: 0x180000100, expect: []uint32{3}, words: []uint32{4}}}
	for _, c := range []struct {
		a, b uint32
		want bool
	}{{1, 3, true}, {2, 4, true}, {2, 3, true}, {1, 9, false}, {9, 3, false}} {
		dir := t.TempDir()
		b := fakeCache(strangeUUID, 5)
		le.PutUint32(b[0x4000:], c.a)
		le.PutUint32(b[0x4100:], c.b)
		if err := os.WriteFile(filepath.Join(dir, mainCacheFile), b, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := patchesFit(dir, patches); got != c.want {
			t.Errorf("%d %d: %v", c.a, c.b, got)
		}
	}
	if patchesFit(t.TempDir(), patches) {
		t.Error("they fit a directory with no cache")
	}
}

func TestCryptexDirStaysInRoot(t *testing.T) {
	for target, want := range map[string]string{
		"../../private/preboot/Cryptexes/OS": "private/preboot/Cryptexes/OS", "/private/preboot/Cryptexes/OS": "private/preboot/Cryptexes/OS",
		"../../../../../../etc": "etc", "": "private/preboot/Cryptexes/OS",
	} {
		root := t.TempDir()
		if target != "" {
			os.MkdirAll(filepath.Join(root, "System/Cryptexes"), 0o755)
			if err := os.Symlink(target, filepath.Join(root, "System/Cryptexes/OS")); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := cryptexDir(root, "OS", false); got != want {
			t.Errorf("%q: %q, want %q", target, got, want)
		}
	}
}

// What the app's test reads (tests/host/FirmwareProfileTest.java) is what inspect prints.
// FWPREP_UPDATE=1 writes it again.
func TestInspectJSONIsWhatTheAppReads(t *testing.T) {
	f := fakePhone()
	f.products = append(f.products, "iPhone15,2")
	other := f.ids[0]
	other.product, other.board = "iPhone15,2", "d73ap"
	f.ids = append(f.ids, other)
	in, err := f.inspect(t, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range in.Profiles {
		p.Archive.Size = 1 // the archive's own depends on Go's compressor
	}
	got, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := os.Getenv("FWPREP_INSPECT_JSON")
	if path == "" {
		path = "../../tests/host/data/inspect.json"
	}
	if os.Getenv("FWPREP_UPDATE") != "" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		t.Skip("not beside the repository (with-apfs.sh): give FWPREP_INSPECT_JSON")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("inspect prints\n%s", got)
	}
}
