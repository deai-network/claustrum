"""Writes joined/<seed>.list.gz and joined/<seed>.tar.gz: the lists of 20 folders and
the archives that the engine's own ``joined`` writes for them. It needs the engine's
packages optio-agents and optio-host, and the folder of ``piece_kit.py`` and
``test_join.py`` of optio-agents' tests, on the Python path. Run it in this folder."""
import asyncio
import gzip
import io
import random
import tarfile

from optio_agents.task_save.file_list import FileEntry
from piece_kit import FakeTree, random_changes
from test_join import contents, join_all, piece_between

NAMES = ("line\nbreak", "not \udcff\udcfe utf-8", "-rf", '{"end":{}}', "back\\slash", "é ő",
         "long " * 25, "f" * 60 + "/" + "g" * 60)
OWNERS = ((0, 0, "root", "root"), (3_000_000, 4_000_000_000, "", ""), (1000, 1000, "u" * 31, "g" * 31))
DEVICES = (("a pipe", tarfile.FIFOTYPE, 0, 0), ("null", tarfile.CHRTYPE, 1, 3))


def odd(rng, tree):
    """What a folder can hold besides."""
    for name in rng.sample(NAMES, 4):
        path = rng.choice(("", "src/", "docs/")) + name
        if not tree.exists(path):
            tree.write(path, rng.randbytes(rng.randrange(400)), mode=rng.choice((0o600, 0o4755, 0o444)))
    link = f"src/out {rng.random()}"
    tree.symlink(link, "../" * rng.randrange(1, 45) + "\udcfe")
    tree.link(link, rng.choice(("", "docs/", "src/", "zz/")) + f"again {rng.random()}")


def values(rng, tree):
    for path in tree.paths():
        if rng.random() < 0.2:
            tree.touch(path, rng.choice((-1, -86400 * 3650, 0, 2**31, 2**33 + 1)))
        if rng.random() < 0.2:
            tree.chown(path, rng.choice(OWNERS))
        if tree.kind(path) == "d" and rng.random() < 0.4:
            tree.chmod(path, rng.choice((0o555, 0o500, 0o1777, 0o2755)))


def with_devices(archive):
    """The archive with DEVICES at its end; FakeTree has none."""
    out = io.BytesIO()
    with tarfile.open(fileobj=io.BytesIO(archive), errors="surrogateescape") as old, tarfile.open(
            fileobj=out, mode="w:gz", format=tarfile.GNU_FORMAT, errors="surrogateescape") as new:
        for member in old:
            new.addfile(member, old.extractfile(member) if member.isreg() else None)
        for name, kind, major, minor in DEVICES:
            member = tarfile.TarInfo("./" + name)
            member.type, member.devmajor, member.devminor = kind, major, minor
            new.addfile(member)
    return out.getvalue()


def for_the_program(files):
    def field(value):
        return ("" if value is None else str(value)).encode("utf-8", "surrogateescape") + b"\0"
    rows = [field(1)]
    for e in files.values():
        rows += map(field, (e.kind, e.mode, e.size, e.mtime, *e.owner, e.path, e.target, e.sha))
    return b"".join([*rows, field("end"), field(len(files))])


async def make(seed):
    rng = random.Random(seed)
    tree = FakeTree()
    random_changes(rng, tree, big=0)
    odd(rng, tree)
    base = tree.archive()
    devices = {}
    if seed % 2:
        base = with_devices(base)
        devices = {name: FileEntry(name, "o", 0o640, 0, 1_600_000_000, None, (1000, 1000, "agent", "agents"), None)
                   for name, *_ in DEVICES}
    pieces = [base]
    for _ in range(seed % 4):
        was = contents(tree)
        random_changes(rng, tree, big=0)
        odd(rng, tree)
        pieces.append(piece_between(rng, was, tree))
    values(rng, tree)
    files = {**tree.file_list(), **devices}
    with open(f"joined/{seed:02}.list.gz", "wb") as f:
        f.write(gzip.compress(for_the_program(files), mtime=0))
    with open(f"joined/{seed:02}.tar.gz", "wb") as f:
        f.write(await join_all(pieces, files))


for seed in range(20):
    asyncio.run(make(seed))
