// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/blacktop/go-plist"
)

// What an IPSW says of itself: BuildManifest.plist names, for each hardware configuration and
// way of restoring it (a BuildIdentity), the archive's member for each component. Nothing here
// goes by a member's name, its size or a build number, and nothing but the small metadata is
// unpacked: the archive's directory is at its end, and members are read where they are.

// Limits on what is read into memory: many times what a firmware's are, and small enough that
// an archive made to exhaust the phone's memory does not.
const (
	maxManifestBytes    = 64 << 20
	maxRestoreBytes     = 8 << 20
	maxTreeBytes        = 16 << 20
	maxKernelcacheBytes = 256 << 20
	maxIdentities       = 4096
)

// failureCode says what kind of failure an error is, for a program to act on.
type failureCode string

const (
	failInvalidArchive  failureCode = "invalid-archive"
	failMissingMember   failureCode = "missing-member"
	failUnsafePath      failureCode = "unsafe-path"
	failMetadata        failureCode = "malformed-metadata"
	failOversized       failureCode = "oversized-metadata"
	failInconsistent    failureCode = "inconsistent-metadata"
	failAmbiguous       failureCode = "ambiguous-identity"
	failUnsupportedDev  failureCode = "unsupported-device"
	failUnsupportedForm failureCode = "unsupported-format"
	failStorage         failureCode = "insufficient-storage"
	failCancelled       failureCode = "cancelled"
	failChanged         failureCode = "firmware-changed"
	failUnknownRoot     failureCode = "unrecognized-root"
	failOther           failureCode = "failed"
)

type firmwareError struct {
	code failureCode
	err  error
}

func (e *firmwareError) Error() string { return e.err.Error() }
func (e *firmwareError) Unwrap() error { return e.err }

func failf(code failureCode, format string, args ...any) error {
	return &firmwareError{code, fmt.Errorf(format, args...)}
}

func codeOf(err error) failureCode {
	var f *firmwareError
	if errors.As(err, &f) {
		return f.code
	}
	return failOther
}

// The manifest's components that iDroid reads.
const (
	componentSystem     = "OS"
	componentTree       = "DeviceTree"
	componentKernel     = "KernelCache"
	componentOSCryptex  = "Cryptex1,SystemOS"
	componentAppCryptex = "Cryptex1,AppOS"
)

// buildIdentity is one BuildIdentity of the manifest.
type buildIdentity struct {
	Index       int    `json:"index"`
	ProductType string `json:"productType,omitempty"`
	BoardConfig string `json:"boardConfig"`
	BoardID     uint64 `json:"boardID"`
	ChipID      uint64 `json:"chipID"`
	Variant     string `json:"variant,omitempty"`
	Behavior    string `json:"restoreBehavior,omitempty"`
	// members are the archive's members by component, for the components above.
	Members map[string]string `json:"members"`
}

type ipsw struct {
	source     io.ReaderAt
	size       int64
	manifest   [sha256.Size]byte
	files      map[string][]*zip.File
	version    string
	build      string
	products   []string
	identities []buildIdentity
	warnings   []string
}

func (a *ipsw) warn(format string, args ...any) {
	if w := fmt.Sprintf(format, args...); !slices.Contains(a.warnings, w) {
		a.warnings = append(a.warnings, w)
	}
}

// openIPSW reads the archive's directory and metadata.
func openIPSW(source io.ReaderAt, size int64) (*ipsw, error) {
	z, err := zip.NewReader(source, size)
	if err != nil {
		return nil, failf(failInvalidArchive, "not a readable IPSW: %w", err)
	}
	a := &ipsw{source: source, size: size, files: map[string][]*zip.File{}}
	for _, f := range z.File {
		a.files[f.Name] = append(a.files[f.Name], f)
	}
	if err := a.readManifest(); err != nil {
		return nil, err
	}
	if err := a.readRestore(); err != nil {
		return nil, err
	}
	a.resolveProducts()
	return a, nil
}

// member is the archive's one member of this name.
func (a *ipsw) member(name string) (*zip.File, error) {
	if clean, err := safeRel(name); err != nil || clean == "" || strings.Contains(name, "\\") {
		return nil, failf(failUnsafePath, "the firmware's metadata names an unsafe path %q", name)
	}
	switch f := a.files[name]; len(f) {
	case 0:
		return nil, failf(failMissingMember, "the archive has no member %s", name)
	case 1:
		return f[0], nil
	default:
		return nil, failf(failInvalidArchive, "duplicate member %s", name)
	}
}

// read is a small member's contents, checked against the archive's CRC.
func (a *ipsw) read(name string, limit int64) ([]byte, error) {
	f, err := a.member(name)
	if err != nil {
		return nil, err
	}
	if f.UncompressedSize64 > uint64(limit) {
		return nil, failf(failOversized, "%s has %d bytes, over the limit of %d", name, f.UncompressedSize64, limit)
	}
	r, err := f.Open()
	if err != nil {
		return nil, failf(failInvalidArchive, "%s: %w", name, err)
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, failf(failInvalidArchive, "%s: %w", name, err)
	}
	if int64(len(b)) > limit {
		return nil, failf(failOversized, "%s is over the limit of %d bytes", name, limit)
	}
	return b, nil
}

// section is a member in place, where it is stored.
func (a *ipsw) section(name string) (io.ReaderAt, int64, error) {
	f, err := a.member(name)
	if err != nil {
		return nil, 0, err
	}
	return storedSection(a.source, a.size, f, name)
}

// decodePlist parses untrusted metadata: a parser that fails in its own way fails as an error.
func decodePlist(name string, b []byte, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = failf(failMetadata, "%s: malformed property list: %v", name, r)
		}
	}()
	if _, err := plist.Unmarshal(b, v); err != nil {
		return failf(failMetadata, "%s: malformed property list: %w", name, err)
	}
	return nil
}

// plistNumber is an ID as manifests write them: "0x8110", or a number.
func plistNumber(v any) (uint64, bool) {
	switch n := v.(type) {
	case string:
		u, err := strconv.ParseUint(strings.TrimSpace(n), 0, 64)
		return u, err == nil
	case uint64:
		return n, true
	case int64:
		return uint64(n), n >= 0
	}
	return 0, false
}

func (a *ipsw) readManifest() error {
	const name = "BuildManifest.plist"
	b, err := a.read(name, maxManifestBytes)
	if err != nil {
		return err
	}
	a.manifest = sha256.Sum256(b)
	var m struct {
		ProductVersion        string
		ProductBuildVersion   string
		SupportedProductTypes []string
		BuildIdentities       []map[string]any
	}
	if err := decodePlist(name, b, &m); err != nil {
		return err
	}
	if m.ProductVersion == "" || m.ProductBuildVersion == "" {
		return failf(failMetadata, "%s: no product version or build", name)
	}
	if len(m.BuildIdentities) == 0 {
		return failf(failMetadata, "%s: no BuildIdentities", name)
	}
	if len(m.BuildIdentities) > maxIdentities {
		return failf(failOversized, "%s: %d BuildIdentities", name, len(m.BuildIdentities))
	}
	a.version, a.build, a.products = m.ProductVersion, m.ProductBuildVersion, m.SupportedProductTypes
	for i, raw := range m.BuildIdentities {
		id := buildIdentity{Index: i, Members: map[string]string{}}
		info, _ := raw["Info"].(map[string]any)
		str := func(d map[string]any, k string) string { s, _ := d[k].(string); return s }
		id.BoardConfig = strings.ToLower(str(info, "DeviceClass"))
		id.Variant, id.Behavior = str(info, "Variant"), str(info, "RestoreBehavior")
		id.ProductType = str(raw, "Ap,ProductType")
		var board, chip bool
		id.BoardID, board = plistNumber(raw["ApBoardID"])
		id.ChipID, chip = plistNumber(raw["ApChipID"])
		if !board || !chip {
			a.warn("BuildIdentity %d has no board or chip ID: left out", i)
			continue
		}
		if b := str(info, "BuildNumber"); b != "" && b != a.build {
			return failf(failInconsistent, "BuildIdentity %d is of build %s, the firmware of %s", i, b, a.build)
		}
		components, _ := raw["Manifest"].(map[string]any)
		for _, c := range []string{componentSystem, componentTree, componentKernel, componentOSCryptex, componentAppCryptex} {
			entry, _ := components[c].(map[string]any)
			entryInfo, _ := entry["Info"].(map[string]any)
			if p := str(entryInfo, "Path"); p != "" {
				id.Members[c] = p
			}
		}
		a.identities = append(a.identities, id)
	}
	if len(a.identities) == 0 {
		return failf(failMetadata, "%s: no usable BuildIdentity", name)
	}
	return nil
}

// readRestore holds Restore.plist, where there is one, against the manifest.
func (a *ipsw) readRestore() error {
	const name = "Restore.plist"
	if len(a.files[name]) == 0 {
		a.warn("the archive has no %s", name)
		return nil
	}
	b, err := a.read(name, maxRestoreBytes)
	if err != nil {
		return err
	}
	var r struct {
		ProductVersion        string
		ProductBuildVersion   string
		SupportedProductTypes []string
	}
	if err := decodePlist(name, b, &r); err != nil {
		return err
	}
	if r.ProductBuildVersion != "" && r.ProductBuildVersion != a.build ||
		r.ProductVersion != "" && r.ProductVersion != a.version {
		return failf(failInconsistent, "%s says %s (%s), BuildManifest.plist %s (%s)", name,
			r.ProductVersion, r.ProductBuildVersion, a.version, a.build)
	}
	if len(a.products) == 0 {
		a.products = r.SupportedProductTypes
	}
	return nil
}

// resolveProducts fills in the model of the identities that do not name it: the only one the
// firmware supports, or the one the identity's own device tree is of.
func (a *ipsw) resolveProducts() {
	trees := map[string]string{}
	for i := range a.identities {
		id := &a.identities[i]
		if id.ProductType != "" {
			continue
		}
		if len(a.products) == 1 {
			id.ProductType = a.products[0]
			continue
		}
		member := id.Members[componentTree]
		model, seen := trees[member]
		if !seen && member != "" {
			if dt, err := a.deviceTree(member); err != nil {
				a.warn("the model of board %s is unknown: %v", id.BoardConfig, err)
			} else {
				m, _ := dt.prop("model")
				model = cstr(m)
			}
			trees[member] = model
		}
		id.ProductType = model
	}
}

func (a *ipsw) deviceTree(member string) (*dtNode, error) {
	b, err := a.read(member, maxTreeBytes)
	if err != nil {
		return nil, err
	}
	dt, _, err := parseTree(b)
	if err != nil {
		return nil, failf(failUnsupportedForm, "%s: %w", member, err)
	}
	return dt, nil
}

// variantRank orders the ways of restoring one configuration: what a customer's erase install
// puts on the device first, and never a research or recovery system unless it is asked for.
func (id *buildIdentity) variantRank() int {
	v := strings.ToLower(id.Variant)
	for _, other := range []string{"research", "recovery", "internal", "development", "factory"} {
		if strings.Contains(v, other) {
			return 0
		}
	}
	if strings.EqualFold(id.Behavior, "Erase") {
		return 3
	}
	if id.Behavior == "" {
		return 1
	}
	return 2
}

// fingerprint stands for this archive and this choice in it: the manifest, the BuildIdentity, and
// what the archive's directory says of the members it names (their sizes and checksums). An
// archive with another build, or another image in it, has another.
func (a *ipsw) fingerprint(id *buildIdentity) string {
	h := sha256.New()
	fmt.Fprintf(h, "%x %d %d\n%q %q %q\n", a.manifest, a.size, id.Index, id.ProductType, id.BoardConfig, a.build)
	for _, c := range []string{componentSystem, componentTree, componentKernel, componentOSCryptex, componentAppCryptex} {
		fmt.Fprintf(h, "%s %q", c, id.Members[c])
		for _, f := range a.files[id.Members[c]] {
			fmt.Fprintf(h, " %d %d %d %08x", f.Method, f.UncompressedSize64, f.CompressedSize64, f.CRC32)
		}
		fmt.Fprintln(h)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (id *buildIdentity) layout() string {
	var b strings.Builder
	for _, c := range []string{componentSystem, componentTree, componentOSCryptex, componentAppCryptex} {
		b.WriteString(id.Members[c] + "\x00")
	}
	return b.String()
}

// hardware is one configuration the firmware is for: a model may have several boards.
type hardware struct{ product, board string }

func (a *ipsw) hardware() []hardware {
	var out []hardware
	for _, id := range a.identities {
		if h := (hardware{id.ProductType, id.BoardConfig}); id.ProductType != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// choose is the identity to install for a model: board and variant, where not "", narrow it.
// Several that name the same members are one; several that do not are the caller's to choose
// from, never the first of them.
func (a *ipsw) choose(product, board, variant string) (*buildIdentity, error) {
	var boards, variants []string
	var best []*buildIdentity
	rank := -1
	for i := range a.identities {
		id := &a.identities[i]
		if id.ProductType != product || board != "" && !strings.EqualFold(id.BoardConfig, board) {
			continue
		}
		if !slices.Contains(variants, id.Variant) {
			variants = append(variants, id.Variant)
		}
		r := id.variantRank()
		if variant != "" {
			if !strings.EqualFold(id.Variant, variant) {
				continue
			}
			r = 1
		}
		if !slices.Contains(boards, id.BoardConfig) {
			boards = append(boards, id.BoardConfig)
		}
		if r > rank {
			rank, best = r, nil
		}
		if r == rank && !slices.ContainsFunc(best, func(o *buildIdentity) bool {
			return o.layout() == id.layout() && o.BoardConfig == id.BoardConfig
		}) {
			best = append(best, id)
		}
	}
	switch {
	case len(variants) == 0:
		what := product
		if board != "" {
			what += " (" + board + ")"
		}
		return nil, failf(failUnsupportedDev, "the firmware %s (%s) is not for %s but for %s",
			a.version, a.build, what, strings.Join(a.products, ", "))
	case len(best) == 0:
		return nil, failf(failAmbiguous, "no variant %q for %s: there are %q", variant, product, variants)
	case len(boards) > 1:
		return nil, failf(failAmbiguous, "%s has several boards, choose one: %s", product, strings.Join(boards, ", "))
	case len(best) > 1 || variant == "" && rank == 0:
		return nil, failf(failAmbiguous, "%s has several variants, choose one: %q", product, variants)
	}
	return best[0], nil
}

// kernelVersion is the version string of the identity's kernel, or "": what uname answers on
// the device, and nothing but the string is taken of the kernel.
func (a *ipsw) kernelVersion(id *buildIdentity) string {
	member := id.Members[componentKernel]
	if member == "" {
		return ""
	}
	b, err := a.read(member, maxKernelcacheBytes)
	if err == nil && len(b) > 0 && b[0] == 0x30 {
		b, err = im4pPayload(b)
	}
	if err != nil {
		a.warn("the kernel's version is unknown: %v", err)
		return ""
	}
	v := findDarwinVersion(b)
	if v == "" {
		a.warn("the kernel's version is unknown: %s does not say it", member)
	}
	return v
}

const darwinPrefix = "Darwin Kernel Version "

// findDarwinVersion finds the whole string, "Darwin Kernel Version N.N.N: DATE; root:...".
// A kernel also has the bare prefix, in formats and in other strings.
func findDarwinVersion(b []byte) string {
	for {
		at := bytes.Index(b, []byte(darwinPrefix))
		if at < 0 {
			return ""
		}
		b = b[at:]
		end := bytes.IndexByte(b[:min(len(b), 192)], 0)
		if end > 0 {
			if v := string(b[:end]); darwinRelease(v) != "" {
				return v
			}
		}
		b = b[len(darwinPrefix):]
	}
}

// darwinRelease is the N.N.N of a kernel's version string (kern.osrelease), or "" where it is
// not one: the string goes into a file of lines and to every guest process.
func darwinRelease(version string) string {
	rest, ok := strings.CutPrefix(version, darwinPrefix)
	if !ok || strings.ContainsFunc(version, func(r rune) bool { return r < ' ' || r > '~' }) {
		return ""
	}
	release, tail, ok := strings.Cut(rest, ":")
	parts := strings.Split(release, ".")
	if !ok || tail == "" || len(parts) != 3 {
		return ""
	}
	for _, p := range parts {
		if n, err := strconv.Atoi(p); err != nil || n < 0 || n > 999 || strconv.Itoa(n) != p {
			return ""
		}
	}
	return release
}

func zipMethod(m uint16) string {
	switch m {
	case zip.Store:
		return "stored"
	case zip.Deflate:
		return "deflate"
	}
	return fmt.Sprintf("unsupported (%d)", m)
}

// localName is the name a member has beside the firmware's other files.
func localName(member string) string { return path.Base(member) }
