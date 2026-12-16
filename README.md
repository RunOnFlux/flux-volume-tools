# flux-volume-tools

Minimal container image used by FluxOS to perform file operations on an
application's volume.

```
ghcr.io/runonflux/flux-volume-tools
```

## What it is for

FluxOS exposes a file API over an application's volume — the dashboard file
browsers for WordPress, Minecraft, Palworld and Rust are built on it. This image
runs those operations inside a throwaway container, with only the target volume
mounted, rather than on the host.

Each operation gets a fresh container configured with:

| Setting | Effect |
|---|---|
| the app's volume bind-mounted, nothing else | a path that escapes the mount has nowhere to land |
| `ReadonlyRootfs: true` | writes outside the volume fail rather than succeeding into a discarded layer |
| `NetworkMode: none` | a malicious archive cannot phone home |
| `CapDrop: ALL` then `CapAdd: CHOWN, FOWNER, DAC_OVERRIDE` | see below — dropping all three breaks `cp -a` |
| pids and memory limits | bounds a runaway archive |
| `AutoRemove: true` | no stopped container is left for a prune to find |

Containment therefore comes from the container having nowhere to escape *to*,
rather than from a sequence of path checks each caller must remember to run.

Measured on a node, copying a directory owned by uid 33:

```
CapDrop: ALL                            -> files land 0:0
CapDrop: ALL + CHOWN,FOWNER,DAC_OVERRIDE -> files land 33:33 (matches source)
```

`cp -a` cannot restore ownership without `CAP_CHOWN`, and it does not fail when it
can't — it exits 0 having written root-owned files. An app running as a non-root
user then loses access to its own data, silently. Those three capabilities are the
minimum for `cp -a` to mean what it says; the rest stay dropped.

Extraction is the mirror image: archive-recorded uids and modes are
attacker-supplied, so FluxOS runs `tar --no-same-owner --no-same-permissions` to
ignore them, and extracted files land `0:0` whatever the archive claims.

### Copying one volume into another

FluxOS shrinks a volume by copying it into a smaller one: passes while the app
runs, and a last one with it stopped. That container is configured as above but
mounts two volumes: the old one **read-only** at `/s`, the new one at `/d`. It runs

```
rsync -aHAX --numeric-ids --delete --inplace --sparse -x /s/ /d/
```

which keeps owners (as numbers), modes including setuid and setgid, hard links,
ACLs, xattrs and holes; deletes what the old volume no longer holds; and rewrites a
changed file where it is, so a big file needs no second copy's room. The same three
capabilities suffice.

A second benefit: FluxOS must hold `/var/run/docker.sock` to function at all, so
routing filesystem work through Docker adds no new privilege — whereas running
`sudo cp` on the host requires sudoers rules that the planned demotion of FluxOS to
an unprivileged system user is meant to remove.

## `flux-op` — publishing a result atomically

```
flux-op --root <dir> [--discard-staging] [--mkdir] [--max-bytes N] [--max-file-bytes N] \
        [--data-only] [--from-stdin] [--no-replace] [--merge] [--inherit-owner] [--parents] \
        <staging> <destination> -- [command [args...]]
```

The command writes into `<staging>`, never into `<destination>`. Only on success
is the result moved into place. A command that fails, a container that is killed,
and a node that loses power all leave `<destination>` exactly as it was.

**The command may be empty**, and that is how a move and a rename are expressed:
the caller's source already *is* the result, so publishing it is the whole
operation. With `--mkdir` and no command, creating a folder is the same shape:
staging is made here and published under the name the caller asked for.

**`--inherit-owner` gives the result the owner of the folder it lands in**: the
destination itself when it is an existing directory (which a merge fills), and
otherwise the directory that will hold it. This program runs as root, so without
it an upload, an extraction, a new folder or an archive is owned by root, and an
application running as any other user cannot change its own files. Only what is
in staging is re-owned, so a merge leaves what was already there alone. Links are
re-owned themselves and never followed. For a copy or a move it is not used:
their files keep the owners they have.

**`--parents` makes the folders missing above the destination**, so a result can
be published into a folder that is not there yet. Each folder it makes takes the
owner of the folder that receives it, with or without `--inherit-owner`: a folder
owned by root is one an application running as any other user cannot write into.
They are made only once the result is ready to publish, so an operation that
fails makes none, and they stay if the publish is then refused. A level something
else makes at the same moment is used when it is a directory; a file or a link
that leads nowhere at any level refuses the operation, as `mkdir -p` does. A link
along the way is followed, and the only writable place it can lead is the volume.

**`--no-replace` publishes only onto a free name**, and exits **5** when the name
is taken. Without it a publish replaces whatever is at the destination, which is
what an upload and an overwriting move mean.

The refusal is the rename's own — `RENAME_NOREPLACE`, the same call as the
exchange below with the opposite flag — so it is not a look followed by a move.
A caller that checked first would be answering for a moment that has passed: the
application whose volume this is runs throughout and can take the name in
between. Here the kernel compares and moves under the parent directory's lock, so
"it already exists" is true of the instant nothing was written. It is also the
only form that treats a file, an empty directory and a dangling symlink alike,
each of which occupies the name.

Exit **5** rather than a message, because the caller shows an app owner a
different sentence for a name in use than for an operation that failed, and a
status is the one part of a failure that does not depend on which tool inside
this image produced it.

**A command's own status is never passed through.** A command that fails makes
flux-op exit **1** and write `flux-op: command exited N` to stderr. The statuses
flux-op names — `2`, `3`, `4`, `5`, `6` and `143` — therefore come only from
flux-op: unzip exits `3` on a corrupt archive, and zip `5` and `6` on errors of
its own, none of which is the refusal those numbers name here.

`--root` is the volume root as the container sees it. `<staging>` and
`<destination>` must both be inside it, and a publish that would leave it is
refused before anything moves. The caller names `<staging>`: for a move it is the
caller's own path, and for everything else it is scratch the caller chose.

`--discard-staging` says the staging operand is scratch this operation created,
so a FAILURE may throw it away. **Without it, a failure never deletes staging** —
for a move that operand is the only copy of the caller's data. Opt-in rather than
opt-out, because the safe behaviour has to be the one a forgetful caller gets.

It says nothing about success. Once the exchange below has happened the staging
name holds the caller's PREVIOUS data and the destination holds what they asked
for, so that entry is removed either way.

A cancellation arrives as `SIGTERM` (docker `stop`, not `kill`). The command runs
as a child so this program survives to trap it, forwards the signal — a container
stop reaches only PID 1 — and reclaims staging before exiting. `SIGKILL` bypasses
all of that, and the startup sweep remains the backstop for it.

Publishing is ONE step: `renameat2(RENAME_EXCHANGE)` swaps the staging entry and
the destination. There is no in-between state to be interrupted in — either the
entries are swapped or they are not, and the destination holds something complete
either way. A plain `mv` cannot do this: `rename(2)` refuses a non-empty directory
as its target and cannot replace a file with a directory at all, so it would have
to delete first, and a crash in that window loses the destination outright.

Where the platform offers no atomic exchange the publish refuses rather than
falling back. A guarantee that holds on some nodes and not others, decided by
something no caller can see, is worse than none.

The only thing an interrupted operation leaves is its staging entry, and
recovery is one unconditional rule: delete it. Nobody is waiting for it, and the
destination is complete either way. Nothing is recorded, so a sweep reads nothing
the app owner can also write to. FluxOS names staging `.flux-op/<uuid>` at the
volume root, and its startup sweep deletes what it finds there.

`--max-bytes` caps what the command may leave in staging, and `--data-only`
refuses a result holding a FIFO, a socket or a device node — none of which is
data. A FIFO is the one an archive can actually deliver: whatever opens one
without `O_NONBLOCK` waits for a writer that never comes, and `tar` both carries
and recreates them, so one left on a volume is a reader that hangs. Both are
checked on what the command left rather than on what an archive declares about
itself: those figures are written by whoever built the archive, so a bomb simply
lies about them. Staging is discarded on breach and the destination is never
touched.

`--max-file-bytes` holds **while** the command runs, for a command whose output
size is unknown until it is written — an archiver or an extraction. The command
is started under a file-size limit (`RLIMIT_FSIZE`) of that value, so the kernel
stops any one file it writes at exactly that length. The caller sets it from the
volume's free space, and a single-file result — an archive — checked only
afterwards would fill the volume first, leaving the application running on it
nothing to write into. A command the limit stops exits `3`, the same as a result
found over `--max-bytes` afterwards: it is recognised by the signal the limit
sends (zip) or by a file in the result at the limit (tar, whose compressor is the
process the signal reaches). The limit is per file, so a result of many files is
still bounded by the check afterwards.

The kernel compares the offset being written, not the space a file occupies, so
a sparse file counts at its full length under `--max-file-bytes`. A copy, whose
size the caller measures before it starts, is checked only by `--max-bytes`,
which counts what the result occupies — so a sparse file that fits is copied,
still sparse.

**Links are content, and are published.** A symlink among an application's own
files is data its owner put there, and a hard link is what an archive holding one
file twice becomes. What bounds a hostile archive is the container — one volume
mounted, a read-only rootfs, no network — and what bounds a link left in the
result is the reader: FluxOS opens files on a volume with `O_NOFOLLOW` and lists
them with `lstat`, and syncthing carries a link as a link. Deciding it by
classifying archive members instead is the approach whose failures fill the CVE
lists.

A failure anywhere before the publish removes staging immediately rather than
leaving it for the startup sweep — a refused extraction gives the volume its
space back at once, which matters because size is often why it was refused. That
cleanup is disarmed the moment the swap begins, since past that point the same
names refer to the caller's previous data.

This is **atomic visibility, not durability.** You will never see a half-written
result at the destination path. A power cut seconds after a copy can still leave
files whose contents had not reached disk — that is true of `cp` on Linux
generally and is not something this changes.

It lives in the image rather than in the caller so one container does the work
*and* the publish: the "did it succeed" and "put it in place" decisions cannot
drift apart, and no second container spawn is needed per operation. Operands
arrive as positional parameters and are never interpolated into a command
string.

## What a hostile archive cannot do

Extraction is the one operation that runs attacker-supplied *structure* rather
than attacker-supplied bytes, so it is worth recording what stops each classic
archive trick — and which layer actually stops it, because several are not this
program's doing.

| Attempt | Outcome | What stops it |
|---|---|---|
| member named `../../../../etc/evil` | refused, nothing extracted | GNU tar — *"Member name contains '..'"* |
| member named `/etc/hostname` | extracted as `etc/hostname` **inside** the target | GNU tar strips the leading `/` |
| symlink, then a member written *through* it | the link is replaced by a real directory; nothing reaches the target | GNU tar |
| a symlink left in the result | published as a link | the container it was written in, and readers that do not follow one |
| a hard link, or one file under two names | published, counted once | as above |
| a FIFO, socket or device node | refused | `--data-only` |
| a device node | cannot be created at all | `CAP_MKNOD` is dropped; FluxOS also mounts the volume `nodev` |
| a setuid binary | the bit survives extraction, and is **inert** | FluxOS mounts the app volume `nosuid` |
| a member that expands past the free space | stopped as it is written, at the ceiling | `--max-file-bytes` |
| an archive of many tiny files | refused once what it **occupies** exceeds the ceiling | `--max-bytes`, measured on what landed rather than on what the archive declares |
| anything reaching off the volume | nowhere to land | no network, read-only rootfs, the volume is the only mount |

The tiny-files row is measured the way `du` reports by default, not `du -sb`. A file
occupies whole blocks, so twenty thousand one-byte files are 20 KB by their own
account and 82 MB on an ext4 volume — and the ceiling this is compared against is
the volume's free space, which is a count of blocks. Measuring what the files say
would compare two different kinds of number, and pass an extraction that had
already exceeded the limit four thousand times over.

Two of these are worth knowing rather than assuming.

**Two layers stop a hostile archive, and only one is ours.** GNU tar refuses a
member whose name climbs out of the extraction directory, and refuses to write
through a symlink it restored; `unzip` does neither. The container is what holds
when the extractor does nothing — every host-backed mount is read-only except the
one volume — and `test/container/adversarial_test.go` asserts that over the whole
mount table rather than over a list of paths somebody thought of.

**The setuid bit is preserved, and that is fine.** tar restores it and this
program does not strip it, because the mount is where it is neutralised — one
place, covering every route such a file can arrive by, including a plain copy.

Verified by running each case in a container configured exactly as the executor
configures one, on a filesystem that can hold the bits being tested. A bind mount
from a macOS host silently drops setuid, which makes that row look safe when it
is not being tested at all.

## Contract

The image guarantees these binaries, with GNU / Info-ZIP semantics:

| Binary | Package | Why not the busybox applet |
|---|---|---|
| `cp`, `mv` | `coreutils` | predictable GNU semantics (busybox does implement `-T`) |
| `tar` | `tar` | busybox tar has no `--no-same-owner` |
| `unzip` | `unzip` | busybox's applet has no zip64, capping archives at 4 GB |
| `zip` | `zip` | busybox has no zip applet at all |
| `gzip` | busybox | applet is sufficient |
| `rsync` | `rsync` | no busybox applet; built with ACL and xattr support |
| `find` | `findutils` | busybox's applet has no `-cmin`, which picks what a copy's last pass compares |

`mv` is guaranteed but never driven: a move is a publish whose source is already
the result, so `flux-op` renames rather than running anything. It is in the
contract because the image promises it, and the test holds the image to it —
`cp`'s guarantee was checked by grepping `--help` for `-T`, which busybox also
lists and also implements, so the one case that existed to catch coreutils being
dropped passed without it.

There is no entrypoint. The executor always supplies argv.

## Consuming it

FluxOS pins a release in `ZelBack/config/volumeToolsImage.json`: the tag, the
manifest list digest, and each architecture's image id. A node accepts only an
image whose id matches its own architecture's entry, whether it came from a peer
or from GHCR.

The image is published for `linux/amd64` and `linux/arm64`. The manifest list
covers both; an image id is per architecture, so a pin needs both ids or it holds
on x86 and fails on every arm node.

## Testing

```
./scripts/test.sh
```

Runs everything CI checks: formatting, `go vet` — twice, because the container
tests sit behind a build tag the plain run never compiles — the unit tests with
`-race`, both published architectures plus the host build, then it builds the
image and runs the container suite against it.

The two halves answer different questions and neither substitutes for the other:

| | what it covers |
|---|---|
| `go test ./cmd/...` | what `flux-op` **decides** — the exchange, the ceiling, the recovery rule, what is refused |
| `go test -tags docker ./test/container/` | what the **image** does, in a container configured exactly as the executor configures it |

Run the second half through the script rather than by hand. It needs a build tag
*and* a freshly built image, so `go test ./...` runs none of it and still reports
success.

`-count=1` is not optional for the container half: the image is an input the test
cache cannot see, so rebuilding it and running again reports the previous result
without ever starting a container. The script passes it.

## Releasing

`.github/workflows/build.yml` builds both architectures and pushes to GHCR on:

- a push to `main` (tagged `latest`)
- a version tag `v*` (tagged with the version)
- a weekly schedule, which is how Alpine patch releases reach the image
- manual dispatch

It requires no secrets — GHCR publishing uses the automatic `GITHUB_TOKEN` with
`packages: write`.

The container suite asserts each binary above is the expected implementation
(`TestToolchainIsTheExpectedImplementation`), so a change in Alpine's packaging
fails the build rather than shipping a busybox applet into production.

**The image that is published is the image that was tested.** Each architecture is
built once, pushed by digest with no tag on it, and then pulled back out of the
registry and tested through it. Only once both have passed does a final job
assemble the manifest list from those digests — so a tag never names bytes that
nothing ran. Building again to publish would not do: the Dockerfile pins a minor
Alpine tag and installs unpinned packages, so two builds minutes apart are not
required to agree.

A digest carrying no tag is not published in any useful sense — nothing can
resolve to it without already knowing it — so a failed run leaves an unreferenced
digest and no tag.

The run summary prints the whole pin, ready to paste: the tag and both
per-architecture image ids. The ids are the digests of each image's own *config*,
which is what FluxOS verifies against, and they cannot be derived from the
manifest list digest alone.

Actions are pinned to commit SHAs rather than to major tags. A major tag is
mutable and every job holds `packages: write`.
