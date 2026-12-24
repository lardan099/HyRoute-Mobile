"""Reproduce the metadata inventory for the exact 2.2.94 IPA. Python 3.11+.

Usage: python inspect_sr_2294.py path/to/file.ipa > inventory.json
Reads only load commands, unprotected metadata and public app resources.
Never installs or executes the app or its scripts.
"""
import collections
import hashlib
import json
import re
import struct
import sys
import zipfile

IPA_SHA = "5c70fdb6d33876468bdaa0b48860b078ab25ac9ad3487f454b7edeace9f74d7c"
BASE = 0x100000000
ROOT = "Payload/Shadowrocket.app/"
TUN = ROOT + "PlugIns/PacketTunnel.appex/"
TARGETS = {"Shadowrocket", "WidgetExtension", "Shortcuts", "Today", "Intents", "PacketTunnel"}

# Selected zero-based fields from the public ngtcp2_callbacks ABI. Interpret
# only slots in the common prefix. This does not identify a library version.
SLOTS = {
    3: "handshake_completed", 8: "recv_stream_data", 9: "acked_stream_data_offset",
    10: "stream_open", 11: "stream_close", 14: "extend_max_local_streams_bidi",
    20: "path_validation", 22: "stream_reset", 25: "extend_max_stream_data",
    27: "handshake_confirmed", 28: "recv_new_token", 31: "recv_datagram",
    32: "ack_datagram", 33: "lost_datagram", 35: "stream_stop_sending",
}
ANCHORS = {
    0: "client_initial", 2: "recv_crypto_data", 5: "encrypt", 6: "decrypt",
    7: "hp_mask", 13: "recv_retry", 19: "update_key", 29: "delete_crypto_aead_ctx",
    30: "delete_crypto_cipher_ctx", 34: "get_path_challenge_data", 36: "version_negotiation",
}


def va(offset):
    return hex(BASE + offset)


class Image:
    def __init__(self, data):
        self.b = data
        self.protected = (0, 0)
        self.sections = {}
        self.instructions = {}
        self.name = {}
        self.functions = set()
        self.refs = {}
        self.bind = {}
        p = 32
        for _ in range(self.u32(16)):
            cmd, length = self.read("II", p)
            if cmd == 0x2C:
                start, size, flag = self.read("III", p + 8)
                assert flag == 1
                self.protected = start, start + size
            elif cmd == 0x19:
                for j in range(self.u32(p + 64)):
                    k = p + 72 + 80 * j
                    sec, seg, addr, size, pos = self.read("16s16sQQI", k)
                    key = (seg.rstrip(b"\0").decode(), sec.rstrip(b"\0").decode())
                    if pos:
                        assert addr == pos + BASE
                        self.sections[key] = (pos, size)
                        if self.u32(k + 64) & 0x80000400 or key == ("__TEXT", "__text"):
                            self.instructions["/".join(key)] = (pos, size)
            elif cmd == 0x26:
                fs, length_fs = self.read("II", p + 8)
            elif cmd == 0x80000034:
                dyld = self.u32(p + 8)
            elif cmd == 2:
                sym, count, strings, _ = self.read("IIII", p + 8)
            p += length
        assert p <= self.protected[0]
        start, end = self.protected
        self.code_coverage = {}
        for key, (pos, size) in self.instructions.items():
            overlap = max(0, min(pos + size, end) - max(pos, start))
            self.code_coverage[key] = {"size": size, "outside_protected": size - overlap}
        for i in range(count):
            idx, kind, _, _, addr = self.read("IBBHQ", sym + 16 * i)
            if kind == 15 and idx:
                self.name[addr - BASE] = self.cstr(strings + idx)
        addr = delta = shift = 0
        for pos in range(fs, fs + length_fs):
            byte, = self.read("B", pos)
            delta |= (byte & 127) << shift
            if byte >= 128:
                shift += 7
            elif delta:
                addr += delta
                self.functions.add(addr)
                delta = shift = 0
            else:
                break
        self.fixups(dyld)

    def read(self, fmt, pos):
        start, end = self.protected
        if pos < end and pos + struct.calcsize("<" + fmt) > start:
            raise ValueError("outside metadata")
        return struct.unpack_from("<" + fmt, self.b, pos)

    def u32(self, pos):
        return self.read("I", pos)[0]

    def cstr(self, pos):
        if pos < self.protected[1]:
            raise ValueError("outside linkedit")
        return self.b[pos:self.b.index(0, pos)].decode("utf-8", "replace")

    def fixups(self, dyld):
        _, starts, imports, names, count, fmt, _ = self.read("7I", dyld)
        assert fmt == 1
        imports = [self.cstr(dyld + names + (self.u32(dyld + imports + i * 4) >> 9))
                   for i in range(count)]
        starts += dyld
        for seg in range(self.u32(starts)):
            offset = self.u32(starts + 4 + 4 * seg)
            if not offset:
                continue
            info = starts + offset
            _, size, kind, base, _, pages = self.read("IHHQIH", info)
            assert kind == 6  # DYLD_CHAINED_PTR_64_OFFSET
            for page in range(pages):
                first, = self.read("H", info + 22 + 2 * page)
                if first == 0xFFFF:
                    continue
                assert first < size
                pos = base + page * size + first
                while True:
                    word, = self.read("Q", pos)
                    if word >> 63:
                        self.bind[pos] = imports[word & 0xFFFFFF]
                    else:
                        self.refs[pos] = word & ((1 << 36) - 1)
                    stride = (word >> 51) & 0xFFF
                    if not stride:
                        break
                    pos += stride * 4

    def classes(self):
        pos, size = self.sections["__DATA_CONST", "__objc_classlist"]
        rows = {}
        for i in range(size // 8):
            obj = self.refs[pos + 8 * i]
            ro = self.refs[obj + 32] & ~7
            fields = self.refs.get(ro + 48)
            props = self.refs.get(ro + 64)
            parent = self.bind.get(obj + 8) or self.name.get(self.refs.get(obj + 8), "")
            ivars = []
            if fields:
                step, count = self.read("II", fields)
                for j in range(count):
                    iv = fields + 8 + j * step
                    ivars.append((self.u32(self.refs[iv]), self.u32(iv + 28)))
            rows[va(obj)] = dict(index=i, name=self.name.get(obj, "").removeprefix("_OBJC_CLASS_$_"),
                                 parent=parent.removeprefix("_OBJC_CLASS_$_"),
                                 instance_size=self.u32(ro + 8), fields=ivars,
                                 properties=self.u32(props + 4) if props else 0)
        return rows

    def tables(self):
        begin, length = self.sections["__DATA_CONST", "__const"]
        starts = sorted(self.functions)
        gaps = {va(a): b - a for a, b in zip(starts, starts[1:])}
        tables = {}
        for pos, ref in self.refs.items():
            if not begin <= pos < begin + length or self.name.get(ref) != "_ngtcp2_crypto_client_initial_cb":
                continue
            anchor_slots = [i for i, label in ANCHORS.items()
                            if self.name.get(self.refs.get(pos + 8 * i)) == "_ngtcp2_crypto_" + label + "_cb"]
            if len(anchor_slots) < 10:
                continue
            fields = {}
            for i, key in SLOTS.items():
                slot = pos + 8 * i
                target = self.refs.get(slot)
                if target in self.functions:
                    fields[key] = va(target)
                elif self.read("Q", slot)[0]:
                    fields[key] = "unresolved"
                else:
                    fields[key] = None
            tables[va(pos)] = dict(anchors=anchor_slots, callbacks=fields,
                                   bytes_to_next_start={k: gaps[v] for k, v in fields.items() if v in gaps})
        return tables


def rule_counts(config):
    count = collections.Counter()
    options = collections.Counter()
    in_rules = False
    for line in config.splitlines():
        line = line.strip()
        if line.startswith("["):
            in_rules = line == "[Rule]"
        elif in_rules and line and not line.startswith(("#", ";")):
            parts = [s.strip() for s in line.split(",")]
            count[parts[0]] += 1
            options.update(parts[3:])
    return {"types": dict(count), "options": dict(options)}


def inspect(ipa):
    with open(ipa, "rb") as f:
        if hashlib.file_digest(f, "sha256").hexdigest() != IPA_SHA:
            raise ValueError("This inventory is specific to Shadowrocket 2.2.94 build 3564")
        result = dict(sha256=IPA_SHA, images={}, actions={})
        with zipfile.ZipFile(f) as z:
            for path in z.namelist():
                name = path.split("/")[-1]
                if name == "extract.actionsdata":
                    actions = json.loads(z.read(path))["actions"]
                    result["actions"][path.split("/")[-3]] = {
                        k: [p["name"] for p in v.get("parameters", [])] for k, v in actions.items()}
                if name not in TARGETS:
                    continue
                image = Image(z.read(path))
                classes = image.classes()
                result["images"][name] = {
                    "function_starts": len(image.functions), "class_count": len(classes),
                    "named": sum(bool(c["name"]) for c in classes.values()),
                    "protected": [hex(x) for x in image.protected],
                    "instruction_sections": image.code_coverage,
                    "function_starts_outside_protected": sum(
                        not image.protected[0] <= va < image.protected[1] for va in image.functions),
                    "classes": classes,
                }
                if name == "PacketTunnel":
                    result["quic_tables"] = image.tables()
            runtime = z.read(TUN + "runtime.js").decode()
            result["runtime_js_sha256"] = hashlib.sha256(runtime.encode()).hexdigest()
            methods = runtime.split("const jsbMethodId = {", 1)[1].split("};", 1)[0]
            result["script_methods"] = {k: int(v) for k, v in re.findall(r"^  ([A-Z_]+): (\d+),", methods, re.M)}
            result["default_config"] = rule_counts(z.read(ROOT + "default.conf").decode("utf-8-sig"))
            result["lua_hooks"] = {n.split("/")[-1]: re.findall(r"function (wa_lua_\w+)\(", z.read(n).decode())
                                   for n in z.namelist() if n.startswith(TUN) and n.endswith(".lua")}
        assert set(result["images"]) == TARGETS
        assert len(result["script_methods"]) == 21
        tables = result["quic_tables"]
        assert len(tables) == 8
        assert all("unresolved" not in t["callbacks"].values() for t in tables.values())
        assert sum(bool(t["callbacks"]["recv_datagram"]) for t in tables.values()) == 4
        return result


if __name__ == "__main__":
    print(json.dumps(inspect(sys.argv[1]), indent=2, sort_keys=True))
