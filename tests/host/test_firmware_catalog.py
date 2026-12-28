#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""The known firmwares are listed three times, for the languages that read them: fwprep
(install.go, compat.go), the app's downloads (Device.java) and Docker's (fetch-firmware.py).
fwprep's is the one that counts; the others name the same members of the same builds."""

import importlib.util
import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


def fwprep():
    text = (ROOT / "tools/fwprep/install.go").read_text()
    names = dict(re.findall(r'^\t(\w+)\s+= "([^"]+)"', text, re.M))
    sizes = dict(re.findall(r"^\t(\w+)\s+= (\d+)$", text, re.M))
    value = lambda s: s[1:-1] if s.startswith('"') else names.get(s, sizes.get(s, s))
    out = {}
    table = text[text.index("var firmwares = "):text.index("// members are what install reads")]
    for device, fields in re.findall(r'^\t("[^"]+"|\w+):\s*\{([^{}\n]+)\},$', table, re.M):
        f = [value(x.strip()) for x in fields.split(", ")]
        out[value(device)] = {"size": int(f[0]), "members": {f[i] for i in (1, 3, 5)} - {""} | {"Firmware/all_flash/" + f[7]}}
    builds = {}
    compat = (ROOT / "tools/fwprep/compat.go").read_text()
    for device, version, build in re.findall(r'^\t("[^"]+"|\w+):\s+\{"([\d.]+)", "(\w+)", \w', compat, re.M):
        builds[value(device)] = (version, build)
    for device, version, build in re.findall(r'^\t("[^"]+"|\w+):\s+\{"([\d.]+)", "(\w+)", "', compat, re.M):
        builds[value(device)] = (version, build)
    return out, builds


def app():
    text = (ROOT / "app/src/dev/idroid/panel/Device.java").read_text()
    out = {}
    for m in re.finditer(r'^    [A-Z]+\("([^"]+)", (?:"[^"]*", ){3}"([^"]+)", "([^"]+)", (.*?)\n    ?(?=/\*\*|[A-Z]+\(|\s*/\*\* The model)', text, re.M | re.S):
        body = m.group(4)
        members = re.search(r"new String\[\] \{(.*?)\}", body, re.S).group(1)
        out[m.group(1)] = {
            "version": (m.group(2), m.group(3)),
            "size": int(re.search(r"(\d{9,})L,\s*new String", body).group(1)),
            "members": set(re.findall(r'"([^"]+)"', members)),
            "url": "".join(re.findall(r'"([^"]+)"', body[body.index('"https:'):body.index("new String")])),
        }
    return out


class FirmwareCatalog(unittest.TestCase):
    def test_app(self):
        known, builds = fwprep()
        self.assertGreaterEqual(len(known), 5)
        ours = app()
        self.assertEqual(set(ours), set(builds))
        for device, f in ours.items():
            with self.subTest(device):
                self.assertEqual(f["version"], builds[device])
                if device in known:  # an Apple TV's is an update, in a table row of its own
                    self.assertEqual(f["size"], known[device]["size"])
                    self.assertEqual(f["members"], known[device]["members"])

    def test_docker(self):
        spec = importlib.util.spec_from_file_location("fetch_firmware", ROOT / "docker/fetch-firmware.py")
        docker = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(docker)
        known, builds = fwprep()
        ours = app()
        for device, f in docker.DEVICES.items():
            with self.subTest(device):
                self.assertEqual(set(f["members"]), known[device]["members"])
                self.assertEqual(f["url"], ours[device]["url"])
                self.assertIn(builds[device][1], f["name"])


if __name__ == "__main__":
    unittest.main()
