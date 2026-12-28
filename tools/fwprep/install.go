// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	apfs "github.com/blacktop/go-apfs"
	"github.com/blacktop/go-apfs/types"
	"github.com/blacktop/go-plist"
	"golang.org/x/sys/unix"
)

// The IPSW and the members of it the app downloads, with their sizes unpacked: as in
// FirmwareDownload.java, which changes with them (it has the device tree's packed size).
const (
	ipswSize       = 11435790353
	systemImage    = "141-10327-223.dmg.aea"
	systemSize     = 8388608000
	cryptexImage   = "141-09773-235.dmg.aea"
	cryptexSize    = 2415919104
	deviceTree     = "DeviceTree.d27ap.im4p"
	deviceTreeDir  = "Firmware/all_flash/" // in the IPSW; the download keeps the base name
	deviceTreeSize = 51568
)

// The App cryptex (Cryptex1,AppOS in the IPSW's BuildManifest): Safari's settings pane and
// its daemons. The iPad's IPSW has the same image.
const (
	appCryptexImage = "141-08824-252.dmg"
	appCryptexSize  = 16777216
)

// A device's firmware: its IPSW and the members of it install reads. A watch has no OS
// cryptex: its shared cache is on the System volume. An Apple TV has no IPSW at all: Apple
// publishes only the full OTA update, which has the System volume's files (ota.go).
type firmwareSet struct {
	ipswSize        int64
	systemImage     string
	systemSize      uint64
	cryptexImage    string // "" when the firmware has none
	cryptexSize     uint64
	appCryptexImage string // "" when the firmware has none (Safari's App cryptex)
	appCryptexSize  uint64
	deviceTree      string
	deviceTreeSize  uint64
	ota             string // the update, where there is no IPSW: the rest but the tree's name is "" and 0
	otaSize         int64
}

const (
	phoneDevice = "iPhone14,7"
	macDevice   = "MacBookAir10,1"
	tvDevice    = "AppleTV14,1"
)

// The firmwares the app downloads, by device: the members an install of them reads. An IPSW
// from elsewhere needs no entry here (openArchive). Device.java lists the same IPSW members.
var firmwares = map[string]firmwareSet{
	phoneDevice: {ipswSize, systemImage, systemSize, cryptexImage, cryptexSize, appCryptexImage, appCryptexSize, deviceTree, deviceTreeSize, "", 0},
	"Watch7,1":  {5578255034, "141-08453-168.dmg.aea", 5033164800, "", 0, "", 0, "DeviceTree.n207sap.im4p", 39613, "", 0},
	// MacBook Air (M1): macOS 27.2.1 (26B131).
	macDevice: {25595954706, "141-12228-174.dmg.aea", 11274289152, "141-12293-176.dmg.aea", 2415919104, "141-12233-179.dmg", 54525952, "DeviceTree.j313ap.im4p", 43208, "", 0},
	// iPad mini (6th generation), Wi-Fi: iPadOS 27.2.1 (24B156), laid out as the phone's.
	"iPad14,1": {11076975641, "141-10472-224.dmg.aea", 8053063680, "141-09336-234.dmg.aea", 2415919104, appCryptexImage, appCryptexSize, "DeviceTree.j310ap.im4p", 40079, "", 0},
	// HomeView: 27.3 (24V669), laid out as the watch's.
	"HomeAccessory17,1": {8534079936, "141-74088-081.dmg.aea", 7449083904, "", 0, "", 0, "DeviceTree.j490ap.im4p", 48817, "", 0},
	// Apple TV 4K (3rd generation): tvOS 27.3 (24K312).
	tvDevice: {
		deviceTree: "DeviceTree.j255ap.im4p",
		ota:        "e5684ea174d0f327dbd3b8ecb297520eb0aa24f6d6d0a79facce1273800e80b3.aea",
		otaSize:    4966055936,
	},
}

// members are what install reads of the firmware's IPSW, the device tree first; the
// large AEA images are read in place, so they must be stored, not compressed.
func (f firmwareSet) members() []ipswMember {
	m := []ipswMember{{deviceTreeDir + f.deviceTree, f.deviceTreeSize, false}}
	if f.appCryptexImage != "" {
		m = append(m, ipswMember{f.appCryptexImage, f.appCryptexSize, false})
	}
	if f.cryptexImage != "" {
		m = append(m, ipswMember{f.cryptexImage, f.cryptexSize, true})
	}
	return append(m, ipswMember{f.systemImage, f.systemSize, true})
}

const (
	iosCacheDir = "System/Library/Caches/com.apple.dyld"
	macCacheDir = "System/Library/dyld"
)

// Only filter the volume that holds the cache. On the phone, writing the symbols
// just to remove them in prepareCache would cost another 1.25 GB.
func installEntries(system bool, cacheDir string) entryFilter {
	return func(dir string, entries []apfs.Entry) []apfs.Entry {
		if system && dir == "" {
			// The APFS driver's placeholder does not belong in the root.
			return slices.DeleteFunc(entries, func(e apfs.Entry) bool { return e.Name == ".file" })
		}
		if cacheDir == "" || dir != cacheDir {
			return entries
		}
		entries = slices.DeleteFunc(entries, func(e apfs.Entry) bool {
			return e.Type == uint16(types.DT_REG) && discardCacheFile(e.Name)
		})
		// The largest subcache sorts last by name. Start it alongside the others.
		for i, e := range entries {
			if strings.HasSuffix(e.Name, ".dyldlinkedit") {
				entries[0], entries[i] = entries[i], entries[0]
				break
			}
		}
		return entries
	}
}

// Rebase and rewrite each subcache while its pages are still hot. Waiting for the
// entire volume to be written can cost a second read of several GB on a phone.
func installOptions(dest string, system bool, cacheDir string) extractOptions {
	opts := extractOptions{filter: installEntries(system, cacheDir)}
	if cacheDir != "" {
		prefix := filepath.Join(dest, cacheDir) + "/"
		host := HostOptions()
		opts.afterWrite = func(path string) error {
			if name, ok := strings.CutPrefix(path, prefix); ok && cacheFileName.MatchString(name) {
				return prepareCacheFile(path, host, false)
			}
			return nil
		}
	}
	return opts
}

// openLocal reads the members of an IPSW in place, less the tiny device tree, which it
// writes to treePath: large AEA members are never copied.
func openLocal(source *os.File, fw firmwareSet, img func(string) string, treePath string) (func(string) (*image, error), error) {
	archive, err := openLocalIPSW(source, fw)
	if err != nil {
		return nil, err
	}
	tree, err := archive.tree()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(treePath, tree, 0600); err != nil {
		return nil, err
	}
	return func(name string) (*image, error) {
		if !archive.isStored(name) {
			tmp := img(name) + ".local"
			if err := archive.extractFile(name, tmp); err != nil {
				return nil, err
			}
			im, err := openImage(tmp)
			os.Remove(tmp)
			return im, err
		}
		r, size, err := archive.section(name)
		if err != nil {
			return nil, err
		}
		return openImageSource(img(name), r, size)
	}, nil
}

// mkdirInRoot makes dir, a path under root, and refuses one that the links of the volume
// already unpacked there lead out of it.
func mkdirInRoot(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.MkdirAll(rel, 0o755)
}

// firmwareSource is where an install reads one firmware from.
type firmwareSource struct {
	device  string
	fw      firmwareSet
	profile *firmwareProfile // nil for a known firmware's downloaded members until they are a root
	open    func(name string) (*image, error)
	origin  string // installation.Source
	treeTo  string // where the device tree is, or an update's goes
}

// unpack is extract. Replaced in tests, which have no APFS image.
var unpack = extract

// openArchive reads an IPSW by what it says of itself: any build, by any members' names.
func openArchive(source *os.File, device, board, variant, dir, treePath string, r *report) (*firmwareSource, error) {
	size, err := source.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, failf(failInvalidArchive, "local IPSW must be seekable: %w", err)
	}
	a, in, err := inspectIPSW(source, size, device, board, variant)
	if err != nil {
		return nil, err
	}
	for _, w := range in.Warnings {
		fmt.Fprintln(os.Stderr, "fwprep:", w)
	}
	p := in.Profiles[0]
	r.set(msRecognized, msReached, "")
	r.set(msMetadata, msReached, "")
	r.describe(p)
	if err := p.unsupported(); err != nil {
		return nil, err
	}
	r.set(msHardware, msReached, p.Device.BoardConfig)
	r.set(msArchive, msReached, "")
	tree, err := a.read(p.Archive.DeviceTree.Path, maxTreeBytes)
	if err != nil {
		return nil, err
	}
	dt, _, err := parseTree(tree)
	if err != nil {
		return nil, failf(failUnsupportedForm, "%s: %w", p.Archive.DeviceTree.Path, err)
	}
	if m, _ := dt.prop("model"); cstr(m) != "" && cstr(m) != device {
		return nil, failf(failInconsistent, "%s is the device tree of %s, not of %s", p.Archive.DeviceTree.Path, cstr(m), device)
	}
	if err := os.WriteFile(treePath, tree, 0o600); err != nil {
		return nil, err
	}
	fw := firmwareSet{systemImage: p.Archive.System.Path}
	if c := p.Archive.OSCryptex; c != nil {
		fw.cryptexImage = c.Path
	}
	if c := p.Archive.AppCryptex; c != nil && c.Container != "unknown" && c.Container != "encrypted-dmg" {
		fw.appCryptexImage = c.Path
	}
	open := func(name string) (*image, error) {
		at := filepath.Join(dir, localName(name))
		r, n, err := a.section(name)
		if err == nil {
			return openImageSource(at, r, n)
		}
		// Compressed: inflated beside the root, and gone once it is closed.
		f, err := a.member(name)
		if err != nil {
			return nil, err
		}
		tmp := at + ".local"
		if err := inflateMember(f, tmp); err != nil {
			return nil, err
		}
		im, err := openImage(tmp)
		os.Remove(tmp)
		return im, err
	}
	return &firmwareSource{device, fw, p, open, "ipsw", treePath}, nil
}

// lookBeforeInstalling probes the images of a firmware that is not a known one, so that what
// cannot be prepared is refused before anything is written. The images stay open for the install.
func (s *firmwareSource) lookBeforeInstalling(r *report) error {
	opened := map[string]*image{}
	v := &probed{}
	for _, m := range []struct {
		name string
		to   *volumeView
	}{{s.fw.systemImage, &v.system}, {s.fw.cryptexImage, &v.cryptex}} {
		if m.name == "" {
			continue
		}
		im, err := s.open(m.name)
		if err != nil {
			return err
		}
		opened[m.name] = im
		if *m.to, err = view(im); err != nil {
			return failf(failUnsupportedForm, "%s: %w", m.name, err)
		}
	}
	sv, err := readSystemVersion(v.system)
	if err != nil {
		return failf(failUnsupportedForm, "%s has no system version: %w", s.fw.systemImage, err)
	}
	if sv.ProductBuildVersion != s.profile.OS.Build {
		return failf(failInconsistent, "%s is a system of build %s, the firmware of %s", s.fw.systemImage,
			sv.ProductBuildVersion, s.profile.OS.Build)
	}
	if err := s.profile.probe(v); err != nil {
		return err
	}
	r.describe(s.profile)
	if err := s.profile.unsupported(); err != nil {
		return err
	}
	r.set(msFilesystem, msReached, s.profile.Filesystem.Layout)
	for _, reason := range s.profile.Compatibility.Reasons {
		fmt.Fprintln(os.Stderr, "fwprep:", s.profile.Compatibility.Status+":", reason)
	}
	open := s.open
	s.open = func(name string) (*image, error) {
		if im := opened[name]; im != nil {
			delete(opened, name)
			return im, nil
		}
		return open(name)
	}
	return nil
}

// roomFor checks the storage an install writes to, as far as it can be known before.
func roomFor(p *firmwareProfile, dir string) error {
	var st unix.Statfs_t
	if p.Storage == nil || unix.Statfs(dir, &st) != nil {
		return nil
	}
	free, need := uint64(st.Bavail)*uint64(st.Bsize), p.Storage.Unpacked+p.Storage.Temporary
	if free < need {
		return failf(failStorage, "not enough free storage: %s %s needs about %.1f GB to unpack, and there are %.1f GB",
			p.OS.Family, p.OS.Version, float64(need)/1e9, float64(free)/1e9)
	}
	return nil
}

// finishDescribing completes the profile from the unpacked root and keeps it there. A known
// firmware's install does not depend on it.
func (s *firmwareSource) finishDescribing(root string) error {
	p := s.profile
	if p == nil {
		sv, err := readSystemVersion(dirView{root})
		if err != nil {
			fmt.Fprintf(os.Stderr, "fwprep: no firmware profile: %v\n", err)
			return nil
		}
		p = &firmwareProfile{Schema: profileSchema, OS: profileOS{osFamily(s.device), sv.ProductVersion, sv.ProductBuildVersion, ""},
			Device: profileDevice{ProductType: s.device}}
		s.profile = p
	}
	p.Installation = &installation{Source: s.origin, InstalledAt: now()}
	if err := p.probeRoot(root); err != nil {
		fmt.Fprintf(os.Stderr, "fwprep: cannot look into the unpacked root: %v\n", err)
	}
	return p.save(root)
}

// What says of a directory that it is an install's own, unfinished: there from before the first
// file is unpacked until the root is complete and flushed. Only such a directory is deleted
// without being asked about.
const unfinishedMark = ".idroid-installing"

// A root that is replaced and the one that replaces it are tied by a token drawn for that
// install: in the old one before it is moved aside (replacedMark), and in the new one while it
// is unfinished (unfinishedMark) and from when it is complete until the old one is gone
// (replacesMark). A directory that merely has the backup's name has no such token.
const (
	replacedMark = ".idroid-replaced"
	replacesMark = ".idroid-replaces"
)

// tokenIn is the token a mark holds, "" where there is no mark or none in it.
func tokenIn(dir, mark string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, mark))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

// writeMark puts a mark on the storage, before what goes by it is done.
func writeMark(dir, mark, token string) error {
	return errors.Join(writeFileAtomic(filepath.Join(dir, mark), []byte(token+"\n")), syncDir(dir))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeMarked deletes a directory that has a mark, the mark last: what a deletion that is cut
// short leaves still says whose it is.
func removeMarked(dir, mark string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == mark {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

type rootState int

const (
	rootAbsent     rootState = iota // nothing there, or an empty directory
	rootUnfinished                  // an install that did not end
	rootComplete
	rootUnknown // files, and nothing that says whose: it may be a system with its data
)

// stateOf looks at what is where a root goes. What cannot be looked at is an error, never absent.
func stateOf(root string) (rootState, error) {
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return rootAbsent, nil
	}
	if err != nil {
		return rootUnknown, err
	}
	if !info.IsDir() {
		return rootUnknown, nil
	}
	has := func(name string) bool {
		_, serr := os.Lstat(filepath.Join(root, name))
		if serr != nil && !errors.Is(serr, fs.ErrNotExist) {
			err = errors.Join(err, serr)
		}
		return serr == nil
	}
	unfinished, system, data := has(unfinishedMark), has(".system-volume"), has("private/var/.data-volume")
	entries, rerr := os.ReadDir(root)
	if err = errors.Join(err, rerr); err != nil {
		return rootUnknown, err
	}
	switch {
	case unfinished:
		return rootUnfinished, nil
	case system && data:
		return rootComplete, nil
	case len(entries) == 0:
		return rootAbsent, nil
	}
	return rootUnknown, nil
}

func installed(root string) bool {
	state, err := stateOf(root)
	return err == nil && state == rootComplete
}

// removeUnfinished deletes a directory that is an install's own, and refuses any other.
func removeUnfinished(dir string) error {
	state, err := stateOf(dir)
	if err != nil {
		return failf(failUnknownRoot, "cannot tell what %s is, and it is left as it is: %w", dir, err)
	}
	switch state {
	case rootAbsent, rootUnfinished:
		return removeMarked(dir, unfinishedMark)
	}
	return failf(failUnknownRoot, "%s has files that no unfinished install is known to have left. "+
		"It may be a system with its data, and is left as it is. Move it away, or delete it if nothing in it is needed, and install again", dir)
}

// rootSwap keeps a working root that is where the new one goes until the new one is complete.
// It is the installing goroutine's alone.
type rootSwap struct {
	root, previous string
	token          string
	kept, done     bool
}

// settle ends what a killed install left beside root: its backup is put back, or deleted where
// the root that replaces it is complete. Either only for a backup that is that install's.
func (s *rootSwap) settle() error {
	if _, err := os.Lstat(s.previous); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	state, err := stateOf(s.root)
	if err != nil {
		return err
	}
	token, err := tokenIn(s.previous, replacedMark)
	if err != nil {
		return err
	}
	of := token
	switch state {
	case rootComplete:
		of, err = tokenIn(s.root, replacesMark)
	case rootUnfinished:
		of, err = tokenIn(s.root, unfinishedMark)
	case rootUnknown:
		return removeUnfinished(s.root) // which says so
	}
	if err != nil {
		return err
	}
	if token == "" || of != token {
		return failf(failUnknownRoot, "%s is not known to be a backup that an install made of %s, and is left as it is. "+
			"It may be a system with its data. Move or rename it, or delete it if nothing in it is needed, and install again", s.previous, s.root)
	}
	if state == rootComplete {
		return removeMarked(s.previous, replacedMark)
	}
	if err := removeUnfinished(s.root); err != nil {
		return err
	}
	return s.restore()
}

func (s *rootSwap) restore() error {
	if err := os.Rename(s.previous, s.root); err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.root, replacedMark))
}

func beginRoot(root string) (*rootSwap, error) {
	s := &rootSwap{root: root, previous: root + ".previous"}
	if err := s.settle(); err != nil {
		return nil, err
	}
	token, err := randomUUID()
	if err != nil {
		return nil, err
	}
	s.token = token
	if installed(root) {
		if err := writeMark(root, replacedMark, token); err != nil {
			return nil, err
		}
		if err := os.Rename(root, s.previous); err != nil {
			return nil, err
		}
		s.kept = true
	} else if err := removeUnfinished(root); err != nil {
		return nil, err
	}
	err = os.MkdirAll(root, 0o755)
	if err == nil {
		err = writeMark(root, unfinishedMark, token)
	}
	if err != nil {
		return nil, errors.Join(err, s.rollback())
	}
	return s, nil
}

// complete says that the root is whole and flushed. The mark must not be back after a restart,
// when the root has data.
func (s *rootSwap) complete() error {
	if s.kept {
		if err := writeMark(s.root, replacesMark, s.token); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(s.root, unfinishedMark)); err != nil {
		return err
	}
	return syncDir(s.root)
}

func (s *rootSwap) commit() error {
	s.done = true
	if !s.kept {
		return nil
	}
	if err := removeMarked(s.previous, replacedMark); err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.root, replacesMark))
}

// rollback puts the working root back, once nothing writes into the new one. What a failed
// install left where there was none stays, marked, for the next one to start over.
func (s *rootSwap) rollback() error {
	if s.done || !s.kept {
		return nil
	}
	s.done = true
	failed := s.root + ".failed"
	if err := removeUnfinished(failed); err != nil {
		return err
	}
	if err := os.Rename(s.root, failed); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := s.restore(); err != nil {
		return err
	}
	return removeUnfinished(failed)
}

// install makes a root ikernel boots out of the downloaded members, or of an IPSW, in `root`,
// which must not exist yet or be what an interrupted install left (it is started over). A
// complete root that is there is kept until the new one is complete, and is back if it fails.
// A directory that is neither is refused, whatever it lacks.
func install(args []string) (result error) {
	fl := flag.NewFlagSet("install", flag.ExitOnError)
	firmware := fl.String("firmware", "", "directory of the downloaded members")
	root := fl.String("root", "", "the root to make")
	ikernel := fl.String("ikernel", "", "ikernel, which runs the firmware's newfs_apfs for the disk")
	local := fl.Bool("local-ipsw", false, "read a seekable IPSW on stdin or a passed descriptor")
	socket := fl.String("local-ipsw-socket", "", "private Unix socket for IPSW descriptor")
	keep := fl.Bool("keep", false, "keep the images afterwards")
	device := fl.String("device", phoneDevice, "the device the firmware is for")
	board := fl.String("board", "", "with -local-ipsw: the board, where the model has several")
	variant := fl.String("variant", "", "with -local-ipsw: the BuildIdentity's variant, where it is not the customer's erase install")
	reportTo := fl.String("report", "", "write how far the install got to this file, whether or not it succeeds")
	expect := fl.String("expect", "", "with -local-ipsw: the fingerprint of the profile that was confirmed; another firmware is refused")
	ignoreSpace := fl.Bool("ignore-space", false, "install where there seems to be too little free storage")
	fl.Parse(args)
	if *firmware == "" || *root == "" || *ikernel == "" || fl.NArg() != 0 {
		usage()
	}

	progress := newReport()
	stage, current := msRecognized, ""
	fail := func(err error) {
		for _, id := range milestones { // the first that was not reached
			if !slices.ContainsFunc(progress.Milestones, func(m milestone) bool { return m.ID == id }) {
				stage = id
				break
			}
		}
		progress.set(stage, msFailed, err.Error())
		progress.Failure = &failureNote{stage, current, codeOf(err), err.Error()}
		if progress.Profile != nil {
			progress.Profile.Compatibility.Status = statusFailed
			if c := codeOf(err); c == failUnsupportedDev || c == failUnsupportedForm {
				progress.Profile.Compatibility.Status = statusUnsupported
			}
		}
		if *reportTo != "" {
			if err := progress.write(*reportTo); err != nil {
				fmt.Fprintf(os.Stderr, "fwprep: cannot write %s: %v\n", *reportTo, err)
			}
		}
	}
	defer func() {
		if result != nil {
			fail(result)
		}
	}()

	fw, ok := firmwares[*device]
	if !ok && !*local {
		return failf(failUnsupportedDev, "no firmware known for %s", *device)
	}
	img := func(name string) string { return filepath.Join(*firmware, localName(name)) }
	src := &firmwareSource{device: *device, fw: fw, origin: "catalog",
		open: func(name string) (*image, error) { return openImage(img(name)) }}
	// Where the registry step reads the device tree, which an OTA is unpacked with.
	treePath := img(fw.deviceTree)
	if *local {
		if !ok {
			treePath = filepath.Join(*firmware, "DeviceTree")
		}
		treePath += ".local"
		defer os.Remove(treePath)
		var err error
		if err := os.MkdirAll(*firmware, 0700); err != nil {
			return err
		}
		source := os.Stdin
		if *socket != "" {
			source, err = receiveFirmwareFD(*socket)
			if err != nil {
				return err
			}
			defer source.Close()
		}
		info, err := source.Stat()
		if err != nil {
			return err
		}
		confirmed := func(p *firmwareProfile) error {
			if *expect == "" || p.Archive.Fingerprint == *expect {
				return nil
			}
			return failf(failChanged, "this is not the firmware that was confirmed: it is now %s %s (%s) for %s (%s)",
				p.OS.Family, p.OS.Version, p.OS.Build, p.Device.ProductType, p.Device.BoardConfig)
		}
		switch {
		case fw.ota != "" && info.Size() == fw.otaSize:
			p, err := inspectOTA(source, info.Size())
			if err == nil {
				err = confirmed(p)
			}
			if err != nil {
				return err
			}
			src.profile = p
			src.open = func(name string) (*image, error) { return openImageSource(img(name), source, info.Size()) }
		case ok && fw.ota == "" && info.Size() == fw.ipswSize && *variant == "" &&
			(*board == "" || strings.Contains(fw.deviceTree, "."+strings.ToLower(*board)+".")):
			// A known firmware is read as it always was. What its metadata says besides is
			// taken along, and is not needed.
			if src.open, err = openLocal(source, fw, img, treePath); err == nil {
				if _, in, ierr := inspectIPSW(source, info.Size(), *device, "", ""); ierr == nil {
					src.profile = in.Profiles[0]
					if err := confirmed(src.profile); err != nil {
						return err
					}
				} else if *expect != "" {
					return failf(failChanged, "this is not the firmware that was confirmed: %w", ierr)
				} else {
					fmt.Fprintln(os.Stderr, "fwprep: the IPSW's metadata:", ierr)
				}
				break
			}
			fmt.Fprintln(os.Stderr, "fwprep: not the known firmware, by its members:", err)
			fallthrough
		default:
			if src, err = openArchive(source, *device, *board, *variant, *firmware, treePath, progress); err != nil {
				return err
			}
			if err := confirmed(src.profile); err != nil {
				return err
			}
			fmt.Println("step inspect")
			current = "inspect"
			if err := src.lookBeforeInstalling(progress); err != nil {
				return err
			}
			if !*ignoreSpace {
				if err := os.MkdirAll(filepath.Dir(*root), 0o755); err != nil {
					return err
				}
				if err := roomFor(src.profile, filepath.Dir(*root)); err != nil {
					return err
				}
			}
			fw = src.fw
		}
	}
	for _, id := range []milestoneID{msRecognized, msMetadata, msHardware, msArchive} {
		progress.set(id, msReached, "")
	}
	swap, err := beginRoot(*root)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, swap.rollback())
		}
	}()
	// Asked to stop: the step under way ends as if it had failed, its writers with it, and the
	// one way out below reports it and puts the working root back.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			cancel(failf(failCancelled, "the install was cancelled"))
		case <-ctx.Done():
		}
	}()

	// CI and the app's fwprep.log both capture stderr. Keep the progress
	// protocol on stdout independent of the timings.
	current = ""
	var started time.Time
	step := func(name string) {
		if current != "" {
			fmt.Fprintf(os.Stderr, "fwprep: %s took %s\n", current, time.Since(started).Round(time.Millisecond))
		}
		current, started = name, time.Now()
		fmt.Println("step", name)
	}

	// The System volume, with what restore leaves of the Data volume under private/var.
	mac := osFamily(*device) == "macOS"
	step("system")
	systemImage := fw.systemImage
	if fw.ota != "" && systemImage == "" {
		systemImage = fw.ota
	}
	im, err := src.open(systemImage)
	if err != nil {
		return err
	}
	// Where the cache is: as the volumes were found to have it, or as the known firmware does.
	systemCache, cryptexCache := "", iosCacheDir
	if mac {
		cryptexCache = macCacheDir
	}
	if fw.cryptexImage == "" {
		systemCache = iosCacheDir
	}
	if p := src.profile; p != nil && p.SharedCache != nil && p.SharedCache.Directory != "" {
		if p.SharedCache.OnCryptex {
			systemCache, cryptexCache = "", p.SharedCache.Directory
		} else {
			systemCache, cryptexCache = p.SharedCache.Directory, ""
		}
	}
	if systemImage == fw.ota {
		opts := otaInstallOptions(*root)
		opts.cancel = ctx
		err = extractOTA(im, fw.deviceTree, treePath, *root, opts, progressBytes)
	} else {
		opts := installOptions(*root, true, systemCache)
		opts.cancel = ctx
		err = unpack(im, "", *root, opts, progressBytes)
	}
	im.Close()
	if err != nil {
		return fmt.Errorf("system volume: %w", err)
	}

	// The OS cryptex, where the System volume's System/Cryptexes/OS points, and the shared
	// cache in it; without one the cache is on the System volume.
	cacheDir := filepath.Join(*root, systemCache)
	if fw.cryptexImage != "" {
		step("cryptex")
		cryptexRoot, err := unpackCryptex(src, *root, "OS", fw.cryptexImage, mac, func(dir string) extractOptions {
			opts := installOptions(dir, false, cryptexCache)
			opts.cancel = ctx
			return opts
		}, progressBytes)
		if err != nil {
			return fmt.Errorf("OS cryptex: %w", err)
		}
		if cryptexCache != "" {
			cacheDir = filepath.Join(cryptexRoot, cryptexCache)
		}
	}
	if fw.appCryptexImage != "" {
		// Where the System volume's System/Cryptexes/App points: on the phone and the
		// iPad a link the volume has, which without this dangles, and with it
		// System/Library/PreferenceBundles/MobileSafariSettings.bundle (issue #3163).
		// No progress of its own: it is in the cryptex step, whose count the OS cryptex
		// has just brought to its end, and a second count from zero would take the
		// app's bar back. The image is small beside it.
		if _, err := unpackCryptex(src, *root, "App", fw.appCryptexImage, mac, func(string) extractOptions {
			return extractOptions{cancel: ctx}
		}, nil); err != nil {
			return fmt.Errorf("App cryptex: %w", err)
		}
	}
	progress.set(msFilesystem, msReached, "")

	if err := context.Cause(ctx); err != nil {
		return err
	}
	step("cache")
	if err := patchCache(cacheDir); err != nil {
		return fmt.Errorf("shared cache: %w", err)
	}

	if err := context.Cause(ctx); err != nil {
		return err
	}
	step("registry")
	if err := src.finishDescribing(*root); err != nil {
		return fmt.Errorf("firmware profile: %w", err)
	}
	if src.profile != nil {
		progress.describe(src.profile)
	}
	if _, err := ensureDeviceIdentity(*root); err != nil {
		return fmt.Errorf("device identity: %w", err)
	}
	if err := installRegistry(*root, treePath); err != nil {
		return fmt.Errorf("registry: %w", err)
	}

	if err := context.Cause(ctx); err != nil {
		return err
	}
	step("data")
	if mac {
		if err := prepareMacOSData(*root); err != nil {
			return fmt.Errorf("macOS data volume: %w", err)
		}
	} else {
		if err := prepareData(*root, *ikernel, false, "no"); err != nil {
			return fmt.Errorf("data volume: %w", err)
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	progress.set(msPreparation, msReached, "")

	// What scripts/demo.sh marks a root it installed with.
	for _, f := range []string{".system-volume", "private/var/.data-volume"} {
		if err := os.WriteFile(filepath.Join(*root, f), nil, 0o644); err != nil {
			return err
		}
	}
	// From here on the app takes the root as it is, and the images go, below or by the app: a
	// phone that restarts on its own soon after must not have a root of empty files and
	// nothing to make it from again.
	if err := syncRoot(*root); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil { // the last moment to stop: from here on it is installed
		return err
	}
	if err := swap.complete(); err != nil {
		return err
	}
	if err := swap.commit(); err != nil {
		fmt.Fprintln(os.Stderr, "fwprep: cannot delete the system this one replaces:", err)
	}
	progress.set(msInstalled, msReached, "")
	if err := progress.write(reportPath(*root)); err != nil {
		fmt.Fprintln(os.Stderr, "fwprep: cannot keep the compatibility report:", err)
	}
	if *reportTo != "" {
		if err := progress.write(*reportTo); err != nil {
			fmt.Fprintf(os.Stderr, "fwprep: cannot write %s: %v\n", *reportTo, err)
		}
	}
	if !*keep && !*local {
		for _, name := range []string{fw.systemImage, fw.cryptexImage, fw.appCryptexImage, fw.ota} {
			if name == "" {
				continue
			}
			os.Remove(img(name))
			os.Remove(img(name) + ".key")
		}
	}
	step("done")
	return nil
}

// unpackCryptex unpacks a cryptex where System/Cryptexes/NAME points, which it makes where the
// System volume has nothing there (a Mac's). It returns the directory.
func unpackCryptex(src *firmwareSource, root, name, member string, mac bool, opts func(dir string) extractOptions,
	progress func(files, bytes int64)) (string, error) {
	im, err := src.open(member)
	if err != nil {
		return "", err
	}
	defer im.Close()
	rel, linked := cryptexDir(root, name, mac)
	dir := filepath.Join(root, rel)
	if err := mkdirInRoot(root, dir); err != nil {
		return "", err
	}
	if err := unpack(im, "", dir, opts(dir), progress); err != nil {
		return "", err
	}
	if linked {
		return dir, nil
	}
	links := filepath.Join(root, "System/Cryptexes")
	if err := mkdirInRoot(root, links); err != nil {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(links, name)); os.IsNotExist(err) {
		target, err := filepath.Rel("System/Cryptexes", rel)
		if err != nil {
			return "", err
		}
		return dir, os.Symlink(target, filepath.Join(links, name))
	}
	return dir, nil
}

func progressBytes(files, bytes int64) { fmt.Printf("progress %d %d\n", bytes, files) }

func writePlist(path string, v any) error {
	b, err := plist.Marshal(v, plist.BinaryFormat)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func lastLines(b []byte, n int) string {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return string(bytes.Join(lines, []byte("\n")))
}
