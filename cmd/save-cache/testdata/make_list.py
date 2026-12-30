"""Writes list.fields (the list for the program before it is packed) and list.gz
(the same, gzip), from the entries below. Run it in this folder. Whoever writes
such lists has to give the bytes of list.fields for these entries."""
import gzip
import hashlib

FIELDS = ("kind", "mode", "size", "mtime", "uid", "gid", "user", "group", "path", "target", "sha256")


def sha(data):
    return hashlib.sha256(data).hexdigest()


def entry(kind, path, mode=0o644, size=0, mtime=1_700_000_000, uid=1000, gid=1000,
          user=b"agent", group=b"agents", target=b"", sha256=""):
    return (kind, mode, size, mtime, uid, gid, user, group, path, target, sha256)


ENTRIES = [
    entry("d", b"dir", mode=0o755),
    entry("f", b"dir/a\nline break", size=3, sha256=sha(b"abc")),
    entry("f", b"dir/not \xff\xfe utf-8", size=0, sha256=sha(b""), mtime=-86400),
    entry("f", b"big", size=9 * 2**30, sha256=sha(b"big"), mode=0o4755),
    entry("l", b"link", mode=0o777, target=b"dir/a\nline break"),
    entry("h", b"hard", target=b"big", user=b"", group=b""),
    entry("o", b"pipe", mode=0o600),
]


def field(value):
    return (value if isinstance(value, bytes) else str(value).encode()) + b"\0"


data = field(1) + b"".join(field(v) for e in ENTRIES for v in e) + field("end") + field(len(ENTRIES))
with open("list.fields", "wb") as f:
    f.write(data)
with open("list.gz", "wb") as f:
    f.write(gzip.compress(data, mtime=0))
