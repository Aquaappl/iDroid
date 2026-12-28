// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Looking into a firmware's volumes for what the preparation depends on. The same questions
// are asked of an image before anything is unpacked and of a root that is there already, so
// an unsupported firmware is refused before an install has touched the disk.

// volumeView is what a probe needs of a volume.
type volumeView interface {
	// list is the names in a directory; fs.ErrNotExist where there is none.
	list(dir string) ([]string, error)
	// open is a regular file's contents.
	open(name string) (io.ReaderAt, int64, func() error, error)
}

// dirView is a directory of the host: an unpacked root.
type dirView struct{ root string }

func (v dirView) list(dir string) ([]string, error) {
	r, err := os.OpenRoot(v.root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	entries, err := fs.ReadDir(r.FS(), dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

func (v dirView) open(name string) (io.ReaderAt, int64, func() error, error) {
	r, err := os.OpenRoot(v.root)
	if err != nil {
		return nil, 0, nil, err
	}
	defer r.Close()
	f, err := r.Open(name)
	if err != nil {
		return nil, 0, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		f.Close()
		return nil, 0, nil, err
	}
	return f, info.Size(), f.Close, nil
}

// view is the image's volume. Replaced in tests, which have no firmware.
var view = func(im *image) (volumeView, error) {
	r, err := im.reader()
	if err != nil {
		return nil, err
	}
	return apfsView{r}, nil
}

// apfsVolume is what apfsView needs of the APFS reader.
type apfsVolume interface {
	volumeReader
}

type apfsView struct{ r apfsVolume }

func (v apfsView) lookup(name string) (uint64, error) {
	id := uint64(2) // the root directory
	for part := range strings.SplitSeq(name, "/") {
		if part == "" {
			continue
		}
		entries, err := v.r.ReadDirID(id)
		if err != nil {
			return 0, err
		}
		found := false
		for _, e := range entries {
			if e.Name == part {
				id, found = e.ID, true
				break
			}
		}
		if !found {
			return 0, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
		}
	}
	return id, nil
}

func (v apfsView) list(dir string) ([]string, error) {
	id, err := v.lookup(dir)
	if err != nil {
		return nil, err
	}
	entries, err := v.r.ReadDirID(id)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names, err
}

func (v apfsView) open(name string) (io.ReaderAt, int64, func() error, error) {
	id, err := v.lookup(name)
	if err != nil {
		return nil, 0, nil, err
	}
	f, err := v.r.OpenFileID(id)
	if err != nil {
		return nil, 0, nil, err
	}
	return f, f.Size, func() error { return nil }, nil
}

const mainCacheFile = "dyld_shared_cache_arm64e"

// probeCache finds the volume's shared cache and reads what its preparation depends on: the
// UUID that says which code patches are for it, and how its pointers are chained. nil where
// the volume has no cache.
func probeCache(v volumeView) (*profileCache, error) {
	for _, dir := range []string{iosCacheDir, macCacheDir} {
		names, err := v.list(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		c := &profileCache{Directory: dir}
		for _, n := range names {
			if cacheFileName.MatchString(n) {
				c.Files++
			} else if rest, ok := strings.CutPrefix(n, "dyld_shared_cache_"); ok && !strings.Contains(rest, ".") && c.Architecture == "" {
				c.Architecture = rest
			}
		}
		if !slices.Contains(names, mainCacheFile) {
			if c.Architecture == "" {
				continue
			}
			return c, nil // a cache of another architecture
		}
		c.Architecture = "arm64e"
		for _, n := range names {
			if !cacheFileName.MatchString(n) {
				continue
			}
			if err := c.readFile(v, path.Join(dir, n), n == mainCacheFile); err != nil {
				return nil, fmt.Errorf("shared cache %s: %w", n, err)
			}
		}
		slices.Sort(c.SlideVersions)
		return c, nil
	}
	return nil, nil
}

func (c *profileCache) readFile(v volumeView, name string, first bool) error {
	f, size, done, err := v.open(name)
	if err != nil {
		return err
	}
	defer done()
	hdr := make([]byte, 0x200)
	if size < int64(len(hdr)) {
		return fmt.Errorf("only %d bytes", size)
	}
	if _, err := f.ReadAt(hdr, 0); err != nil && err != io.EOF {
		return err
	}
	if string(hdr[:7]) != "dyld_v1" {
		if first {
			return fmt.Errorf("not a dyld shared cache")
		}
		return nil // as prepareCacheFile
	}
	if first {
		c.UUID = hex.EncodeToString(hdr[0x58:0x68])
	}
	off, count := int64(le.Uint32(hdr[0x138:])), int64(le.Uint32(hdr[0x13c:]))
	if off == 0 || count == 0 {
		return nil
	}
	if count > 256 || off+count*56 > size {
		return fmt.Errorf("mapping table out of range")
	}
	table := make([]byte, count*56)
	if _, err := f.ReadAt(table, off); err != nil && err != io.EOF {
		return err
	}
	for i := int64(0); i < count; i++ {
		sfoff, sfsize := le.Uint64(table[i*56+24:]), le.Uint64(table[i*56+32:])
		if sfsize == 0 {
			continue
		}
		if sfsize < 4 || sfoff > uint64(size) || sfsize > uint64(size)-sfoff {
			return fmt.Errorf("slide info out of range")
		}
		var version [4]byte
		if _, err := f.ReadAt(version[:], int64(sfoff)); err != nil && err != io.EOF {
			return err
		}
		if n := int(le.Uint32(version[:])); !slices.Contains(c.SlideVersions, n) {
			c.SlideVersions = append(c.SlideVersions, n)
		}
	}
	return nil
}

// exists says whether a volume has a file; an error is a volume that cannot be read.
func exists(v volumeView, name string) (bool, error) {
	names, err := v.list(path.Dir(name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return slices.Contains(names, path.Base(name)), err
}

// systemVersion is a volume's SystemVersion.plist.
type systemVersion struct {
	ProductName, ProductVersion, ProductBuildVersion string
}

const systemVersionFile = "System/Library/CoreServices/SystemVersion.plist"

func readSystemVersion(v volumeView) (systemVersion, error) {
	var sv systemVersion
	f, size, done, err := v.open(systemVersionFile)
	if err != nil {
		return sv, err
	}
	defer done()
	if size > 1<<20 {
		return sv, failf(failOversized, "SystemVersion.plist has %d bytes", size)
	}
	b := make([]byte, size)
	if _, err := f.ReadAt(b, 0); err != nil && err != io.EOF {
		return sv, err
	}
	return sv, decodePlist("SystemVersion.plist", b, &sv)
}

// imageContainer says what a system image is, from its first bytes and its last.
func imageContainer(r io.ReaderAt, size int64) string {
	head := make([]byte, 64)
	if size < int64(len(head)) {
		return "unknown"
	}
	if _, err := r.ReadAt(head, 0); err != nil && err != io.EOF {
		return "unknown"
	}
	switch {
	case string(head[:4]) == "AEA1":
		return "aea"
	case string(head[:8]) == "encrcdsa":
		return "encrypted-dmg"
	case string(head[32:36]) == "NXSB":
		return "apfs"
	case isUDIF(r, size):
		return "udif"
	}
	return "unknown"
}

// cryptexDir is where a root's System/Cryptexes/NAME points, as a path in the root: a link the
// iPhone's System volume has. Where there is no link it is by the volume's own layout: a Mac's
// Preboot is mounted under System/Volumes.
func cryptexDir(root, name string, mac bool) (dir string, linked bool) {
	at := "System/Cryptexes"
	if target, err := os.Readlink(filepath.Join(root, at, name)); err == nil {
		p := path.Clean("/" + target)
		if !path.IsAbs(target) {
			p = path.Clean("/" + at + "/" + target)
		}
		if p != "/" && p != "/"+at+"/"+name {
			return p[1:], true
		}
	}
	if mac {
		return "System/Volumes/Preboot/Cryptexes/" + name, false
	}
	return "private/preboot/Cryptexes/" + name, false
}
