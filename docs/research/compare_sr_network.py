"""Compare public symbols and typed metadata. Requires Python 3.11+.

python -B compare_sr_network.py path/to/app.ipa path/to/releases > network.json
The second directory contains local ngtcp2-X.Y.Z.tgz and nghttp3-X.Y.Z.tgz
source archives from the URLs printed by --sources. No target execution,
extraction or automatic network access.
"""
import bisect
import hashlib
import json
import re
import sys
import tarfile
import zipfile
from pathlib import Path

from inspect_sr_2294 import BASE, IPA_SHA, ROOT, TUN, Image, va


def sources():
    for lib, first in (("ngtcp2", 21), ("nghttp3", 14)):
        for minor in range(first, first + 7):
            ver = f"1.{minor}.0"
            url = f"https://codeload.github.com/ngtcp2/{lib}/tar.gz/refs/tags/v{ver}"
            yield lib, ver, f"{lib}-{ver}.tgz", url


def inspect_source(path, lib):
    """Count identifier occurrences in source, not implementations or call sites."""
    identifiers = set()
    fields = []
    with tarfile.open(path, "r:gz") as archive:
        for member in archive:
            parts = member.name.split("/")
            if not member.isfile() or len(parts) < 3 or parts[1] not in ("lib", "crypto"):
                continue
            if not member.name.endswith((".h", ".h.in", ".c", ".inc")):
                continue
            if member.size > 8 * 1024 * 1024:
                raise ValueError(f"Oversize source file {member.name}")
            src = archive.extractfile(member).read().decode("utf-8", "replace")
            src = re.sub(r"/\*.*?\*/|//[^\n]*", " ", src, flags=re.S)
            identifiers.update(re.findall(r"\b" + lib + r"_[a-zA-Z0-9_]+\b", src))
            if parts[1:] == ["lib", "includes", lib, lib + ".h"]:
                body = src.split("typedef struct " + lib + "_callbacks {", 1)[1]
                body = body.split("} " + lib + "_callbacks;", 1)[0]
                fields = re.findall(r"^\s*" + lib + r"_\w+\s+(\w+);", body, re.M)
    if not fields:
        raise ValueError(f"Missing callbacks in {path.name}")
    return identifiers, fields


def mapped_tables(image, fields):
    starts = sorted(image.functions)
    typed = {}
    for addr, prior in image.tables().items():
        base = int(addr, 16) - BASE
        end = base + 8 * len(fields)
        const, size = image.sections["__DATA_CONST", "__const"]
        if end > const + size:
            raise ValueError("table exceeds data section")
        # A scan of static fixups does not capture code references.
        refs = [va(k) for k, v in image.refs.items() if base <= v < end]
        events = {}
        for index, field in enumerate(fields):
            slot = base + 8 * index
            target = image.refs.get(slot)
            if not image.read("Q", slot)[0]:
                continue
            if target not in image.functions:
                raise ValueError(f"Unresolved address in {addr} slot {index}")
            after = starts[bisect.bisect_right(starts, target)]
            events[field] = dict(slot=index, address=va(target), name=image.name.get(target),
                                 bytes_to_next_start=after - target)
        for field, target in prior["callbacks"].items():
            if events.get(field, {}).get("address") != target:
                raise ValueError(f"ABI mismatch in {addr} field {field}")
        typed[addr] = dict(events=events, static_inbound_fixups=refs, anchors=prior["anchors"])
    return typed


def app_resources(z):
    editor = z.read(ROOT + "web/js/rule.js").decode("utf-8")
    rules = re.search(r"\((DOMAIN-SUFFIX\|DOMAIN-KEYWORD[^)]+)\)", editor).group(1).split("|")
    sections = [v for group in re.findall(r"tokenFunction\('([^']+)'", editor)
                for v in group.split(",")]
    default = z.read(ROOT + "default.conf").decode("utf-8-sig")
    rule_lines = default.split("[Rule]", 1)[1].split("\n[", 1)[0].splitlines()
    active = [line.strip().split(",") for line in rule_lines
              if line.strip() and not line.strip().startswith(("#", ";"))]
    ipv6 = sum(line[0] == "IP-CIDR" and ":" in line[1] for line in active)
    scripts = {}
    for name in sorted(z.namelist()):
        if not (name.startswith(TUN) and name.endswith(".lua")):
            continue
        body = z.read(name)
        hooks = {m.group(1): i for i, line in enumerate(body.decode().splitlines(), 1)
                 if (m := re.match(r"function wa_lua_on_(\w+)_cb\(", line))}
        scripts[name.split("/")[-1]] = dict(hooks=hooks, sha256=hashlib.sha256(body).hexdigest())
    return dict(lua=scripts, editor_sections=sections, editor_rule_types=rules,
                default_rule_types=sorted({line[0] for line in active}), default_ipv6_cidr_count=ipv6)


def run(ipa, folder):
    with ipa.open("rb") as f:
        if hashlib.file_digest(f, "sha256").hexdigest() != IPA_SHA:
            raise ValueError("Requires the exact 2.2.94 build 3564 under study")
    with zipfile.ZipFile(ipa) as z:
        image = Image(z.read(TUN + "PacketTunnel"))
        result = dict(sha256=IPA_SHA, resources=app_resources(z), libraries={})
    for lib, ver, file, url in sources():
        path = folder / file
        identifiers, fields = inspect_source(path, lib)
        symbols = {v[1:]: va(k) for k, v in image.name.items() if v.startswith("_" + lib + "_")}
        report = result["libraries"].setdefault(lib, dict(symbols=symbols, comparisons=[]))
        missing = sorted(symbols.keys() - identifiers)
        report["comparisons"].append(dict(version=ver, url=url, missing=missing,
                                           matches=len(symbols) - len(missing),
                                           sha256=hashlib.sha256(path.read_bytes()).hexdigest()))
        if (lib, ver) == ("ngtcp2", "1.27.0"):
            if len(fields) != 48 or fields[45] != "recv_stop_sending":
                raise ValueError("Unexpected callback layout")
            result["ngtcp2_fields"] = fields
            result["ngtcp2_tables"] = mapped_tables(image, fields)
    result["masque"] = {v: va(k) for k, v in image.name.items() if v.startswith("_masque_")}
    return result


if __name__ == "__main__":
    if sys.argv[1:] == ["--sources"]:
        for _, _, file, url in sources():
            print(file, url)
    else:
        print(json.dumps(run(Path(sys.argv[1]), Path(sys.argv[2])), indent=2, sort_keys=True))
