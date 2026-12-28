<!-- SPDX-License-Identifier: GPL-3.0-or-later -->
# Firmware versions: what depends on them, and how

**Scope: iOS 27.0 and later**, and the other systems of that year. 27.2.1 (24B156) is the
regression baseline. iOS 26 and earlier are out of scope and refused: iDroid's own programs
inside the guest are built for 27.0 (`oldestRelease` in `compat.go`). There is no upper end. A
later release is judged by what it has, and is unverified until it was tested.

iDroid was made with one build for each device. This page lists what in the repository goes by
an iOS version, a build or a device, how each of those can be found out instead, and what is
done about it. Line numbers are left out where a name finds the place.

## How it works now

`fwprep` is the one place a firmware is looked into and judged.

```sh
fwprep inspect -json firmware.ipsw                        # every device it is for, seconds, offline
fwprep inspect -json -device iPhone14,7 firmware.ipsw     # one, with its kernel's version
fwprep inspect -device iPhone14,7 -deep firmware.ipsw     # into the images (their key is fetched)
fwprep install -local-ipsw -device iPhone14,7 -report report.json \
       -firmware DIR -root ROOT -ikernel PATH < firmware.ipsw
fwprep profile -root ROOT                                 # an installed system
fwprep report -root ROOT                                  # how far it got
```

| File in `tools/fwprep/` | What it does |
| --- | --- |
| `ipsw.go` | BuildManifest.plist, Restore.plist and the ZIP directory. Chooses the BuildIdentity by model, board and variant. Several that differ are an error to choose from |
| `probe.go` | The same questions asked of an image or of an unpacked root: the shared cache's architecture, UUID and slide info, launchd's job cache, the cryptex links |
| `profile.go` | `FirmwareProfile`, its JSON and its schema. Kept in the root as `System/Library/Caches/idroid/firmware.json` |
| `compat.go` | The capabilities and the status. The only list of builds (`knownBuilds`), which says what has been seen to work and decides nothing else |
| `report.go` | The milestones, kept as `compatibility.json` beside the profile |

An IPSW is installed without an entry in any table. What the app downloads stays a table
(`firmwares` in `install.go`), and an IPSW of exactly that size and those members is read as
it always was. `tests/host/test_firmware_catalog.py` holds the app's and Docker's copies of
the table against it.

**The profile's schema.** `schema` goes up when a field changes its meaning or is removed. A
kept profile of an older schema, a damaged one, or none (every root installed before) is made
again from the root itself. One of a newer schema is left alone and is an error to read.

**What an install does not touch.** The images are opened and found usable before anything is
written. A complete root it replaces is kept as `ROOT.previous` until the new one is complete,
and is back after a failure, a signal, or a kill (at the next install).

- *A stop* (SIGINT, SIGTERM) ends the step under way as a failure would. Its workers have ended
  when the step returns, and only then does the installer, on its one way out, put the old root
  back and write the report.
- *Only its own leftovers are deleted.* `.idroid-installing` is in a root from before the first
  file until it is complete and flushed. A directory with files that has neither that mark nor
  both of a complete root's is left as it is, and the install ends with `unrecognized-root`.
- *Only its own backup is put back or deleted.* The old root, before it is moved, and the new
  one hold the same token, drawn for that install (`.idroid-replaced`, `.idroid-installing`,
  `.idroid-replaces`). A `ROOT.previous` without it is left as it is, and the install ends with
  `unrecognized-root`.
- *Only what was confirmed is installed.* `inspect` gives a profile's `archive.fingerprint`: of
  the manifest, the BuildIdentity chosen, the model, board and build, and the sizes and CRCs of
  the members it names. `install -expect` refuses an archive with another
  (`firmware-changed`). The app always passes it.

**Installations.** In the app, a device's first system stays where it was (`files/` for the
phone). Another build is `installs/BUILD/` in the device's directory, with its own root, Data
volume, disk, settings files, sockets and logs. `Installations.java` says which one the device
is now, and `Device.home` gives its directory. An import goes straight to its place while the
app stays the system it is, so there is nothing to put back when it fails, is cancelled, or the
app is ended. An installation can be chosen only once it has a system. What an import that did
not end left is deleted by the next one: by name, only in a directory marked as an import's
(`importing`), and never where there is a root or a kept one. A root that does not start is
kept as `root.kept-TIME` when another takes its place, and is back as `root` if the app ended
between the two renames. A cancelled fwprep is asked to end, has 15 seconds to clean up, and
has ended before its staging is deleted. Android's own settings for the app (its
SharedPreferences) are shared by all of them.

## Status words

| Status | Meaning |
| --- | --- |
| `verified` | A build and shared cache this project is tested with |
| `experimental` | A known build of a device whose support is experimental, or an unknown one that showed its Home Screen on this phone |
| `untested` | Nothing it needs is known to be missing, and nobody has recorded a boot |
| `partially-supported` | The same, but something optional is missing, which the reasons name |
| `unsupported` | Something required is missing. It is not installed |
| `failed` | An install or the last boot failed. The report has the stage, code and message |

## The audit

Classes: **1** in the firmware's metadata, **2** in its files' structure, **3** seen at run
time, **4** needs code of its own for a version, **5** not possible now.

### Done

| Dependency | Where | Class | Now |
| --- | --- | --- | --- |
| IPSW member names, sizes, archive size | `install.go` `firmwares`, `localipsw.go` | 1 | From the manifest and the ZIP directory for any IPSW that is not a known one |
| Which BuildIdentity | (was: one per file) | 1 | Chosen by model, board and variant. The model comes from the device tree where the manifest does not say it |
| Image format: AEA, UDIF, plain APFS; stored or compressed | `image.go`, `ipsw.go` | 2 | Told from the image. An encrypted disk image (iOS 9 and older) is refused, not decrypted |
| Cryptex or none, where it goes | `install.go` | 1, 2 | The manifest's components. The place is where the System volume's link points |
| Shared cache's place | `install.go`, `loader.cpp` `shared_cache_dir` | 2 | Looked for in the cryptex, then on the System volume |
| Slide info | `cache.go` `applySlideV5` | 2, 4 | v5. Another is refused before anything is written |
| Guest components' minimum iOS | `scripts/build-*.sh`: `-miphoneos-version-min=27.0` | 1 | The capability `guest-components`: older releases are refused |
| Code patches at fixed addresses | `cache.go` `codePatches` | 2, 4 | Made in known caches, and in another only where every one of them fits. Otherwise none, where the install used to fail |
| System version and build | `identity.go`, `bsd_sysctl.cpp` | 1 | From the root's SystemVersion.plist. A phone's root of another build used to answer 27.2.1 (24B156) |
| Darwin release and version | `bsd_sysctl.cpp`, `registry.go` `IOKitBuildVersion` | 2 | From the kernel in the IPSW: `kern_version` in the identity file. The app's own download has no kernel, so those builds answer as before |
| Storage needed | `Device.java` `storageNeeded` | 1 | Estimated from the images' sizes for an unknown build. Measured numbers stay for the known ones |

### Open, in the order they are likely to matter

| Dependency | Where | Class | What it means, and what to do |
| --- | --- | --- | --- |
| iDroid's fixes to iOS's own code | `cache.go` `codePatches` (about 50) | 4 | They are instructions for one cache. Without them another build **needs GPU rendering** (the window server's CPU path is a patch), and has the bugs they fix: wallpapers saved as HEIC, posters, App Library search, AirPlay audio. *Next:* find each target by the function's symbol or Objective-C method and check the code around it, as `macHFPDelay` does |
| dyld's dynamic region | `loader.cpp` `make_dynamic_region` | 4 | Version 3 of the layout is written whatever dyld is there. Another version's dyld is likely to stop at launch. *Next:* read the version from the firmware's dyld and refuse what is not written |
| System calls, Mach traps, MIG routines | `kernel/`, `kernel/gen/` | 3, 4 | Darwin 27's. Numbers are kept between releases, but structures grow and routines are added. An unknown one is in the log (`--log missing`). The capability `kernel-interface` says when the release differs, and does not refuse it |
| IOKit method and structure layouts | `iokit.cpp`, `iosurface.cpp`, `aks.h`, `wifi.cpp` | 3, 4 | The display swap already tells two layouts apart by size. *Next:* the same for the others, as a boot shows them |
| Library constants for the clock's rate | `loader.cpp` `set_counter_rate` | 4 | Checked before they are changed, so another cache keeps its own. Haptics may be silent where the host's counter is not 24 MHz |
| The Bluetooth controller | `bluetooth.cpp` `supported` | 4 | iPhone14,7's 24B156 only, and the log now says so. Another build has no Bluetooth |
| launchd jobs turned off or added | `launchd.go` `launchdDisabledLabels` | 2 | By label. One that is not there does nothing. A new daemon that waits for absent hardware must be found from a slow boot |
| launchd's job cache | `launchd.go`, `/System/Library/xpc/launchd.plist` | 2 | Required, and checked. A firmware without it is refused |
| Setup and migration keys | `data.go` (`SetupVersion`, `setupMigratorVersion`) | 4 | An older or newer Setup may run once |
| Screen, scale, serial and model numbers | `identity.go` `panels`, `registry.go` `*Fills` | 4 | By model. The firmware does not say a panel's size, so a new model needs an entry. Without one it is `unsupported` |
| Private classes in the guest's code | `guest/` (looked up by name in 38 files) | 3 | Most are looked up at run time. Features go missing one by one |
| macOS version strings | `macos.go` (`SystemVersionStampAsString` and others) | 1 | 27.2.1 (26B131) is written. *Next:* take the root's |
| The packages' virtual iOS version | `PackageBootstrap.java`, `idroid-installd.m` | 1 | Says 27.2.1. *Next:* take the root's |
| Phone's other screen shapes | `kernel/gen/island_phones.inc` | 4 | Made for 27.2.1. Used with another model or shape chosen in Settings |
| GPU | `gpu/` | 3 | Takes Metal's compiled shaders and the driver interface of iOS 27. A new Metal version shows in `gpu-host.log` |
| Host scripts | `scripts/sym.sh`, `boot.sh`, `demo.sh` | 1 | Paths of 24B156 under `work/`. For developers only |
| Tests in CI | `.github/workflows/test.yml` `IPSW_URL` | 1 | One firmware, on purpose |

### Not possible now

| What | Why |
| --- | --- |
| A shared cache that is not arm64e (iPhone X and older) | ikernel maps and patches arm64e caches only |
| iOS 26 and earlier | Out of scope, see above |
| Encrypted system images | iDroid does not get around encryption |
| A CPU-drawn screen on an unknown build | It is made by code patches for the known caches |

## What has been tried

Kept by hand from `fwprep report`. **Nothing below but the first row has run on a device or
with Apple's files**: the machine this was written on had neither, so the rest is by tests on
made-up firmwares (`profile_test.go`).

| Firmware (iPhone14,7) | Inspect | Preparation | launchd | SpringBoard | Home Screen | Status |
| --- | --- | --- | --- | --- | --- | --- |
| 27.2.1 (24B156), baseline | not run since this change | not run since this change | before this change | before this change | before this change | verified |
| Another 27.x, newer than 27.2.1 | made-up only | made-up only | not tried | not tried | not tried | unverified |
| 28 and later | made-up only | not tried | not tried | not tried | not tried | unverified |

### To check with a real firmware

1. 27.2.1 through the app's download, from an IPSW, and over an existing install. The profile
   must say `verified`, and nothing else may change.
2. **The next milestone:** a newer 27.x that is not in `knownBuilds`, on `iPhone14,7`, with GPU
   rendering. `inspect -deep` first (the shared cache's UUID, slide info and launchd's job
   cache), then an install and a boot. Fill in its row from `fwprep report`, each column for
   itself.
3. An import that fails, one that is cancelled, and one during which the app is killed. After
   each the system from before opens, with its data.
4. Two installations of the phone: apps and data stay apart as the app switches.

## Adding support for a new version

A new build needs no change to be tried. When it does not work, the report names the stage.
What it then needs goes where its kind is:

- a new chained pointer format: beside `applySlideV5`, with a test on made-up pages;
- a layout that differs: told by its size or a field in it, next to the known one. A version
  number is the last resort, and says why nothing else tells them apart;
- a build that was tested: a line in `knownBuilds`, and its row above.
