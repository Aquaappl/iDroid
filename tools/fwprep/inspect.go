// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
)

// inspection is what `fwprep inspect` says of an IPSW: a profile for each hardware
// configuration it is for, and the BuildIdentities they were chosen from.
type inspection struct {
	Schema                int                `json:"schema"`
	ProductVersion        string             `json:"productVersion"`
	ProductBuildVersion   string             `json:"productBuildVersion"`
	SupportedProductTypes []string           `json:"supportedProductTypes"`
	Profiles              []*firmwareProfile `json:"profiles"`
	BuildIdentities       []buildIdentity    `json:"buildIdentities"`
	Problems              []problem          `json:"problems"` // configurations no profile could be made of
	Warnings              []string           `json:"warnings"`
}

type problem struct {
	ProductType string      `json:"productType"`
	BoardConfig string      `json:"boardConfig,omitempty"`
	Code        failureCode `json:"code"`
	Message     string      `json:"message"`
}

// inspectIPSW describes the archive's configurations: those of one model where product is not "".
func inspectIPSW(source io.ReaderAt, size int64, product, board, variant string) (*ipsw, *inspection, error) {
	a, err := openIPSW(source, size)
	if err != nil {
		return nil, nil, err
	}
	in := &inspection{Schema: profileSchema, ProductVersion: a.version, ProductBuildVersion: a.build,
		SupportedProductTypes: a.products, BuildIdentities: a.identities,
		Profiles: []*firmwareProfile{}, Problems: []problem{}}
	if product != "" {
		// The model asked for is all that is asked: what is wrong with it is the error.
		id, err := a.choose(product, board, variant)
		if err != nil {
			return nil, nil, err
		}
		p, err := a.profile(id, true)
		if err != nil {
			return nil, nil, err
		}
		in.Profiles = append(in.Profiles, p)
	} else {
		for _, h := range a.hardware() {
			id, err := a.choose(h.product, h.board, variant)
			var p *firmwareProfile
			if err == nil {
				p, err = a.profile(id, false)
			}
			if err != nil {
				in.Problems = append(in.Problems, problem{h.product, h.board, codeOf(err), err.Error()})
				continue
			}
			in.Profiles = append(in.Profiles, p)
		}
	}
	in.Warnings = append([]string{}, a.warnings...)
	return a, in, nil
}

func isAEA(f io.ReaderAt) bool {
	var magic [4]byte
	_, err := f.ReadAt(magic[:], 0)
	return err == nil && string(magic[:]) == "AEA1"
}

// inspectOTA describes an update that is one encrypted archive (ota.go). It has no metadata to
// read without unpacking it, so only the ones in the catalog are known, by their size. Its
// contents are checked as they are unpacked.
func inspectOTA(f io.ReaderAt, size int64) (*firmwareProfile, error) {
	for device, fw := range firmwares {
		if fw.ota == "" || fw.otaSize != size || !isAEA(f) {
			continue
		}
		head := make([]byte, min(size, 1<<20))
		if _, err := f.ReadAt(head, 0); err != nil && err != io.EOF {
			return nil, err
		}
		k := knownBuilds[device]
		p := &firmwareProfile{Schema: profileSchema, OS: profileOS{osFamily(device), k.version, k.build, ""},
			Device:  profileDevice{ProductType: device},
			Archive: &profileArchive{Kind: "ota", Size: size, Fingerprint: fmt.Sprintf("%x", sha256.Sum256(head))},
			Storage: &profileStorage{Unpacked: k.unpacked, Needed: k.unpacked + storageReserve, Exact: true}}
		p.evaluate(nil)
		return p, nil
	}
	return nil, failf(failUnsupportedForm, "an update archive iDroid does not know: only an IPSW says what it is for")
}

// probeImages looks into the archive's volumes: what the shared cache is, before anything is
// unpacked. An AEA image's key comes from Apple's key server, unless keys (a directory) has it.
func (a *ipsw) probeImages(p *firmwareProfile, keys string) error {
	v := &probed{}
	for _, m := range []struct {
		m  *profileMember
		to *volumeView
	}{{p.Archive.System, &v.system}, {p.Archive.OSCryptex, &v.cryptex}} {
		if m.m == nil {
			continue
		}
		if m.m.Compression != "stored" {
			return nil // it would have to be unpacked: the install looks again once it is
		}
		r, n, err := a.section(m.m.Path)
		if err != nil {
			return err
		}
		im, err := openImageSource(filepath.Join(keys, localName(m.m.Path)), r, n)
		if err != nil {
			return fmt.Errorf("%s: %w", m.m.Path, err)
		}
		if *m.to, err = view(im); err != nil {
			return failf(failUnsupportedForm, "%s: %w", m.m.Path, err)
		}
	}
	return p.probe(v)
}

// inspectCmd prints what an IPSW is. Exit status 1 is an archive that cannot be read; a
// firmware that is not supported is an answer.
func inspectCmd(args []string) error {
	fl := flag.NewFlagSet("inspect", flag.ExitOnError)
	asJSON := fl.Bool("json", false, "print JSON")
	device := fl.String("device", "", "only this model, with its kernel's version")
	board := fl.String("board", "", "the board, where the model has several")
	variant := fl.String("variant", "", "the BuildIdentity's variant, where it is not the customer's erase install")
	deep := fl.Bool("deep", false, "look into the images too (with -device; an AEA image's key is fetched from Apple's server)")
	socket := fl.String("local-ipsw-socket", "", "private Unix socket for the IPSW's descriptor, in place of a file")
	fl.Parse(args)
	if (*socket == "") != (fl.NArg() == 1) || *deep && *device == "" {
		usage()
	}
	var f *os.File
	var err error
	if *socket != "" {
		f, err = receiveFirmwareFD(*socket)
	} else {
		f, err = os.Open(fl.Arg(0))
	}
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return failf(failInvalidArchive, "the IPSW must be a seekable file: %w", err)
	}
	if isAEA(f) {
		p, err := inspectOTA(f, size)
		if err == nil && *device != "" && *device != p.Device.ProductType {
			err = failf(failUnsupportedDev, "the update is for %s, not for %s", p.Device.ProductType, *device)
		}
		if err != nil {
			return err
		}
		in := &inspection{Schema: profileSchema, ProductVersion: p.OS.Version, ProductBuildVersion: p.OS.Build,
			SupportedProductTypes: []string{p.Device.ProductType}, Profiles: []*firmwareProfile{p},
			BuildIdentities: []buildIdentity{}, Problems: []problem{}, Warnings: []string{}}
		if *asJSON {
			return printJSON(in)
		}
		return in.print(os.Stdout)
	}
	a, in, err := inspectIPSW(f, size, *device, *board, *variant)
	if err != nil {
		return err
	}
	if *deep {
		keys, err := os.MkdirTemp("", "fwprep-inspect")
		if err != nil {
			return err
		}
		defer os.RemoveAll(keys)
		if err := a.probeImages(in.Profiles[0], keys); err != nil {
			return err
		}
	}
	if *asJSON {
		return printJSON(in)
	}
	return in.print(os.Stdout)
}

func (in *inspection) print(out io.Writer) error {
	fmt.Fprintf(out, "%s (%s), %d BuildIdentities\n", in.ProductVersion, in.ProductBuildVersion, len(in.BuildIdentities))
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, p := range in.Profiles {
		fmt.Fprintf(w, "%s\t%s\t%s %s\t%s\t%.1f GB needed\n", p.Device.ProductType, p.Device.BoardConfig, p.OS.Family,
			p.OS.Version, p.Compatibility.Status, float64(p.Storage.Needed)/1e9)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, p := range in.Profiles {
		if len(p.Compatibility.Reasons) > 0 {
			fmt.Fprintf(out, "%s:\n  %s\n", p.Device.ProductType, strings.Join(p.Compatibility.Reasons, "\n  "))
		}
	}
	for _, p := range in.Problems {
		fmt.Fprintf(out, "%s %s: %s: %s\n", p.ProductType, p.BoardConfig, p.Code, p.Message)
	}
	for _, s := range in.Warnings {
		fmt.Fprintf(out, "warning: %s\n", s)
	}
	return nil
}
