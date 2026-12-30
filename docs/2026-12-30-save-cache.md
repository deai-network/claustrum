# save-cache: formats and rules

`cmd/save-cache` keeps the contents of saved files, encrypted, in a cache folder of
the account, and writes a save's archive from them. It is started by an engine that
has the saves elsewhere: the engine sends a save's list, the program asks for the
contents that it lacks and writes the whole archive for `tar`.

The cache may always be lost. Whatever goes wrong with it costs time, never work:
what is read is checked, a failure is one line with a code, and the engine then goes
on without the cache.

## Commands

| Command | Standard input | Answers |
|---|---|---|
| `lay (--cache DIR \| --door SOCKET)` | head, list, then what it asks for, and signs of life | the archive on standard output; lines on descriptor 4 |
| `fill (--cache DIR \| --door SOCKET) --folder DIR` | head with `parts`, one list for each part | one line on standard output |
| `keep --cache DIR --door SOCKET` | head with `key` and `token`; the input's end ends it | `{"ready":true}`, at the end `{"end":{"used","agents","kept","why"}}` |
| `trim --cache DIR` | head, never with `key` | `{"end":{"used","agents","kept","why"}}` |
| `delete --cache DIR` | none, it isn't read | `{"end":{}}` |
| `--version` | | `save-cache <version>` |

`DIR` is `…/optio-save-cache/<32 hex>` as a full and clean path; anything else is wrong
use, so `delete` can remove nothing else.

Exit codes: 0 done; 2 wrong use; 3 no cache possible here; 4 given up. With 3 and 4 the
last line is `{"failed":{"code","text"}}`. Codes: `not-ours`, `no-lock`, `busy`,
`bad-input`, `damaged`, `broken-off`, `io`. A text names no path below the cache's
folder and nothing of the key.

The process sets umask 077, writes no core file, can't be looked into by other
processes of the account, and uses at most 4 processors.

## Standard input

Frames: one byte of type, four bytes of length (big endian, at most 1 MiB), the payload.

| Type | Meaning |
|---|---|
| `H` | the head, JSON |
| `L`, `l` | a piece of a list; the list's end, empty |
| `G`, `g` | a piece of a gzip tar with what was asked for; its end, empty. An empty `G` is a sign of life |

An input that ends early, or a frame where it has no place, is `bad-input`.

| Head | Meaning | In |
|---|---|---|
| `v` | 1 | all |
| `agent`, `key` | whose contents: 32 hex digits; 32 bytes in base64 | `lay`, `fill`, `keep`; `trim` may have `agent`, never `key` |
| `limit` | the cache's size in bytes; null or missing: none | all |
| `most` | what the whole cache may take now; null or missing: only `limit` counts | all |
| `size` | what this agent's contents take packed, all parts together; at least 1 | `lay`, `fill`, `keep` |
| `free` | what stays free on the disk; missing: 2147483648 | all |
| `need`, `for` | what must be free besides, for a folder that comes on the disk of the path `for`; no meaning when that is another disk | all |
| `spare_own` | this agent's contents stay, whatever is missing; missing: true | all |
| `living` | the agents that still exist; null, missing or more than 4,000: not told | all |
| `parts` | `[{"at": path below --folder, or null}]`; null: a part whose folder isn't there | `fill` |
| `token` | what a client has to show at the door, not empty, at most 4 KiB | `keep`; `lay` and `fill` with `--door` |

With `--door` the head of `lay` and `fill` is `v`, `token` and `parts`; a key there is
refused. Paths in the head are UTF-8.

**The list**: gzip over fields, each ended by NUL. First `1`; for each entry
`kind mode size mtime uid gid user group path target sha256`; at the end `end` and the
number of entries. Numbers are decimal, what is missing is empty. Kinds: `f` file, `d`
folder, `l` link, `h` hard link (`target` is the first name), `o` other. Every `f` has a
checksum and no other kind has one. Names are bytes. A field has at most 64 KiB, a list
at most 2,000,000 entries. Absolute paths and `..` are refused.
`cmd/save-cache/testdata/list.fields` is an example, before gzip.

## What `lay` says

- `{"want":"0-12,40"}`: positions in the list, from 0. First every file that isn't there
  whole, and every entry of kind `o`; a file that turns out damaged later is asked for in
  a further `want`. The answer is a gzip tar of those entries, in any order.
  `{"want":""}`: nothing more. The line has no upper length.
- `{"at":12}`: a sign of life, from the work itself.
- `{"end":{"cache_bytes","server_bytes","thrown","used","agents","kept","why"}}`.
  `thrown`: stored files found damaged. When `kept` is false, `why` is `too-large`,
  `no-room`, `disk-full` or `failed`; the archive is right all the same.

The last line comes before the archive's end is written. So what follows it on the same
way is `tar`'s, and a command that ended without such a line has failed. The exit code
says the same as the line: 0 after an `end`, else 3 or 4 with a `failed`. So a laying is good
when there is an `end` and the whole pipe, `tar` too, ended with 0: all members are out
before the `end`, but whether the archive's last block arrived only its reader sees. GNU
`tar` and BusyBox refuse an archive that is cut there. Whoever writes the archive into a file
has to read that file to its end before it counts.

The archive is a GNU tar in a gzip stream that isn't packed: folders with u+rwx, links and
each further name of a link, by their paths; files, those of the cache first; hard links to
files; the folders once more with their own mode and time. Of a link's names the one that
comes first in this order is the link itself and the others are hard links to it, whichever
is the link in the list: GNU `tar` makes a link that leads out, and so each name of it, only
at its end, and can't do it in a read-only folder that it has left by then. An owner's name
above 31 bytes is left out. A file is opened in full before its header goes out, and
compared with its checksum as it passes; a file that is wrong leaves the archive without its
end, so `tar` fails too.

What was given is put into the cache as it passes. When the cache itself fails after the
program has begun with the list's files (it was deleted, its lock is held for too long, the
disk gives an error), `lay` doesn't use it any more: the engine is asked for what the cache
would have given, and the end says `kept` false, `why` `failed`. When the last bookkeeping
failed, nobody counted what the cache takes: `used` and `agents` are missing in that line, and
whoever notes them keeps the numbers from before. The codes `io` and `busy` are for a
cache that fails before that. A `delete` never waits for a `lay` and never says `busy`; a `lay`
that runs beside it goes on without the cache in this way.

`lay` gives signs of life also while it waits for a lock, makes room or opens packs, and
answers the frames that it takes, an empty `G` too, with an `at` where its last line is older
than 5 s. So an engine that reads long before it has something to give, and sends an empty `G`
meanwhile, hears that the program is there; from one that hangs it hears nothing. Both sides
count silence only while they wait for the other, and give up after 60 s without a byte
(`broken-off`).

## What `fill` does

It drops what no list names, before anything is written: the save is committed, and an
agent that rewrote much needs no room for old and new. Then it reads the files that
the cache lacks, each step opened below the one before without following a link, plain
files of the listed size only, and keeps those whose checksum is the list's. A part with
`at` null keeps what is there and reads nothing.

Its line is `{"end":{"read_bytes","thrown","used","agents","kept","why"}}`. `thrown` is 0:
it opens no stored contents, so it finds none damaged; the next `lay` does.

## The door

Where the folder is only seen by one process and the key must stay with another, `keep`
has the key and serves the store on a unix socket, and `lay` and `fill` run with
`--door`. The frames are those of standard input. The first is `T` with the token,
within 5 s and of at most 4 KiB; whoever sends anything else is hung up on. One client
with the token is served at a time.

| To `keep` | Answer |
|---|---|
| `Q`: up to 8,192 checksums | `q`: a byte each, 1 there, 0 not |
| `R`: a checksum | `C`… `c`: the contents; or `x`: gone or damaged, always before the first `C` |
| `W`: checksum, size in 8 bytes; then `C`… `c` | `k` kept, `f` no room, `w` not what the checksum says |
| `N`: up to 8,192 checksums to keep, repeated, at most 2,000,000 in all; then `D`: what wasn't named goes. `D` is empty, or has one byte 1: what stays can't all be read again, so it is begun anew later (see "The limit") | `d` |
| `F`: the end | `e`: `used`, `agents`, `kept`, `why` as JSON |

Requests are served and answered one after the other, in their order, so a client may send
further ones before it has taken an answer. It does so for small files, since a round trip for
each costs more than the rest of the work: up to 64 files to keep, 64 KiB in all, and up to 16
to read, 48 KiB in all. That is so little that all their answers have their room in the socket,
as they must: see below for a client that doesn't take them. `lay` and `fill` compare a small
file with its checksum before they send it. When there is no room for one of a group, `fill`
learns it at the first file after that group. `keep` holds the end of an answer back while the
next request has already begun to come. How the bytes are cut on the way has no meaning.

Before any answer `s`, empty, may come any number of times: still at work. After a
failure, and at a frame, a length or a byte that isn't in the table, `keep` hangs up. A client that is silent after its token isn't hung up on; its
place ends with `keep`. But it has to take what it is told: a sign of life or an answer
that it doesn't take within a second ends the connection for good, since the cache's lock
may be held at that moment. Contents wait for as long as it likes. The socket isn't put in place of anything that is there.

## On the disk

```
~/.cache/optio-save-cache/      0700, the account's own, no link
  <cache: 32 hex>/              0700
    lock                        whoever adds or takes away anything, for that moment
    <agent: 32 hex>/            0700
      lock                      a session with this agent, from its beginning to its end
      used                      empty; its time is the last use
      index                     sealed
      p-<32 hex>                a pack, sealed
      n-<32 hex>                being written
    x-<32 hex>/                 an agent being removed
```

When one of these folders has another mode, the program sets it back to 0700 and goes on, also
when it couldn't open the folder: only for a real folder of the account's own, never through a
link, and never for `~/.cache` or anything above it. A file here that its mode keeps closed gets
0600 again in the same way: only a plain file of the account's own that has no other name. If
that doesn't help, the answer is `io`.

A file is cut every 4 MiB. A full piece has a pack of its own; the last or only piece of
a file shares one with others. A pack is its pieces one after the other, packed with
flate level 1, then sealed. A piece that is there already isn't stored again.

The index is gzip over JSON lines, then sealed: `{"v":1}`; for each file
`["f", <sha256>, [[<pack>, <offset>, <length>, <sha256 of the piece>], …]]`;
`{"files": <number>}`. It names no path. It is written after every 64 packs and at the end.

A file is written in full as `n-…` and then renamed, so a kill leaves the old one or the
new one. Nothing is forced to the disk: a file that a power cut left torn doesn't open and
counts as missing. The agent's next session removes `n-…` and every pack that the index
doesn't name; the next one with the cache's lock removes `x-…`.

Both locks are `flock`, so none outlives its process. After taking one the program looks
whether the file is still the one at that path. With an agent's lock the cache's may be
waited for; with the cache's an agent's is only tried.

**The seal.** Go's own library:

```
file     = magic (9F 4F 43 01 0D 0A 1A 00) | salt (32 random bytes) | AES-256-GCM output
key      = HKDF-SHA256(secret: the agent's key, salt: salt, info: context, 32 bytes)
context  = "optio-save-cache 1" NUL <"pack" or "index"> NUL <cache> NUL <agent> NUL <the file's final name>
nonce    = 12 zero bytes
AAD      = magic | salt
```

Each file has a key of its own, made from fresh random bytes, and is sealed once and never
written over; so a key sees one nonce once. A file under another name, agent or cache
doesn't open. Above 1 GiB nothing is sealed or opened.

What can be seen without the key: how many agents there are, how much each has and when it
was last used, and the sizes and times of its packs.

## The limit

- What the cache takes is counted by looking, before each write and with the cache's lock:
  for every file the larger of its blocks and its size rounded up to 4 KiB. No number is
  stored.
- A session looks at everything at its beginning and at its end. Between them it keeps what
  it found: an agent's folder is not listed again while its device, inode and times stand,
  and a pack that is still listed not looked at again. Both only when the last change is a
  minute old: a folder's time doesn't tell two changes within one tick of the clock apart,
  and some file systems tell a file's blocks late. So what another session writes or removes,
  or a killed one left, shows at the next write. This rests on two things that hold for
  everything written here: with the lock only, and always under a new name. And it needs a file
  system that moves a folder's time when a name in it comes or goes. Where that time never
  moves, a session doesn't see what is written meanwhile, its own writes neither, and can go
  above the limit until the next one begins.
- A write holds the cache's lock from the count to the rename, so several sessions
  together stay within the limit too.
- Room is made by removing whole agents: first those that `living` doesn't name, then the
  longest unused first. Never one that is in use. The head's own agent goes last, and only
  without `spare_own`, or when the cache is above `limit` itself.
- `size` above `limit`: the agent's contents go, `too-large`. `size` above `most` alone:
  what is there stays as far as it fits, nothing new is written, `no-room`. In neither
  case does another agent go for it.
- One agent takes at most `size` + `size`/2 + 64 MiB, never more than `limit`.
- When after a drop its packs have too many dead parts, its contents are removed and filled
  anew. Too many are: packs above `size` + `size`/4 + 64 MiB; or, when a part with `at` null
  names some that are there and so can't be read again, above `size` + 3/8 `size` + 64 MiB.
  In both cases also when the packs and what is still to come would together go over what
  one agent may take. What a sleeping member had then comes from the engine once, when it
  wakes. What is still to come is estimated, from `size` and the living part of each pack:
  for contents that pack very unevenly one round may still end with `no-room`, and the next
  one mends it.
- `need` counts only when `for` and the cache have the same device number. Two subvolumes of
  one btrfs, or two datasets of one ZFS pool, share their free space but not that number: there
  the cache makes no room for a folder that comes. `free` holds there too.
- When nothing more may go: `no-room`. When `free` would not stay free, or the disk
  refuses: `disk-full`, and nobody goes for that. What is stored stays.
- An index that finds no room inside the limit takes the newest pack of its session with it,
  and the next one, until it fits. On a full disk only packs go that no index on the disk
  names yet; what an earlier index names stays, with that index.

## Tests

`whole_test.go` and `kill_test.go` run the program as a whole on a real disk: folders that
change at random, kills at every write, rename and unlink and at random moments, and a
search for anything readable. `go test -short` runs a tenth of the random
folders and a fifth of the random moments. `bench_test.go` has rows for what a large cache and
many small files cost; they run only with `-bench`.
