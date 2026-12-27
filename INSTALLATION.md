# Installing the glitr storage appliance

> **Status: draft.** This guide is aimed at people (and agents) reading it on
> GitHub who want to stand up a working iSCSI storage appliance from scratch on
> **Debian 13** or **Azure Linux 3.0**, including building a test VM.

## What you are installing

`applianced` is a small Go daemon that turns a Linux host into an **iSCSI
storage appliance**. It manages the in-kernel **LIO** iSCSI target directly
through `configfs`, exposing a REST API to create *volumes*
(files on a data disk), register *hosts* (iSCSI initiators by IQN), and *map*
volumes to hosts as LUNs. Initiators then log in with `iscsiadm` and see
ordinary block devices.

The reusable pieces are Go libraries (`lio`, `storage`); `applianced` is the
control plane built on top. Everything below drives `applianced`.

## Requirements

- x86_64 Linux host running **Debian 13 (trixie)** or **Azure Linux 3.0**.
  Both ship the LIO target modules in their stock kernel.
- **root** on that host (for `modprobe`, `configfs`, `mkfs`, `systemctl`).
- A **dedicated data disk** (e.g. `/dev/vdb`) for volume storage. Format it
  **XFS** (done for you by `setup-system`) — XFS reflink gives copy-on-write
  snapshots. Snapshots and clones need a filesystem that supports `FICLONE`,
  whether or not it is a dedicated disk. On one that does not, the appliance
  still serves volumes, but creating a snapshot fails.
- A **second host or VM** to act as the iSCSI initiator for testing
  (`open-iscsi` on Debian, `iscsi-initiator-utils` on Azure Linux).
- To build `applianced`: a **Go toolchain** (see `go.mod` for the version).

## 1. Build `applianced`

Build a static binary (runs on any x86_64 Linux, so you can build once and copy
it to the target host):

```sh
git clone https://github.com/cwedgwood/glitr
cd glitr
CGO_ENABLED=0 go build -o applianced ./cmd/applianced

# install on the appliance host:
sudo install -m0755 applianced /usr/local/sbin/applianced
```

## 2. Preflight — check host readiness (read-only)

```sh
sudo applianced preflight
```

This makes **no changes**. It reports `OK` / `WARN` / `FATAL` for the LIO kernel
modules, other services that manage LIO (`targetcli`'s units and
`lish.service`), and the iSCSI and REST ports. A port in use is a `WARN`, because
both are in use while `applianced` runs: then ask it with `preflight -runtime`
instead. Fix any `FATAL` items before continuing. What `setup-system` checks or
makes itself is not listed.

## 3. `setup-system` — prepare the host (idempotent)

Point it at your blank data disk and let it format, mount, install the service,
and start it:

```sh
sudo applianced setup-system -data-disk /dev/vdb -start
```

What it does (all idempotent, safe to re-run):

- loads the LIO modules and persists them via `/etc/modules-load.d`,
- mounts `configfs`,
- masks conflicting `targetcli` units (a no-op where they aren't installed),
- installs `mkfs.xfs` if missing (`apt-get` on Debian, `tdnf` on Azure Linux),
- formats a blank data disk **XFS** (a disk that is already XFS is kept as it
  is), mounts it at the storage root, and adds an `/etc/fstab` entry if there is
  none,
- makes the directory the kernel saves reservations in (`pr` under the path in
  `/sys/kernel/config/target/dbroot`) and has it written synchronously. If the
  filesystem can't do that, it prints a warning: a crash can then undo the
  latest reservation change,
- installs the systemd unit (`/etc/systemd/system/applianced.service`),
- with `-start`, runs `systemctl enable --now applianced`.

It stops rather than guess when:

- the data disk carries any signature other than XFS — a filesystem, a
  partition table, or a RAID, LVM or LUKS member — or cannot be probed,
- the storage root already holds files the new mount would hide, or another
  device is mounted there,
- `-root` differs from the storage root in `/etc/glitr/applianced.env`, or that
  file isn't written the plain way: `GLITR_ARGS=` once, on one line, with no
  backslash anywhere in the file and quotes only around the whole value,
- the storage root isn't an absolute path of letters, digits, `.`, `_` and `-`,
- the storage root is a bind mount of a directory on the data disk,
- `/etc/fstab` has an entry for the storage root that names another filesystem,
  as after replacing the disk, or that has no `nofail`, without which a missing
  disk stops the host from booting. Replace it with the line in the message and
  run setup again; the disk is formatted by then, and is kept,
- a `targetcli` unit or `lish.service` is active. Stopping one removes its
  exports, so save what you need, run `systemctl disable --now <unit>`, then run
  setup again,
- `lish.service` is enabled, even if it is not running: it would compete with
  `applianced` at the next boot. Run `systemctl disable lish.service` first.

Flags:

- `-data-disk <dev>` — optional. Without it the storage root stays on whatever
  filesystem already holds it, and snapshots work only if that one supports
  `FICLONE`.
- `-root <path>` — storage root, default `/var/lib/glitr`.
- `-force` — format the data disk even if it holds something or cannot be
  probed. **This destroys what is on it.** A disk that is already XFS is still
  kept, if XFS is all that is found on it.
- `-force-mount` — mount the data disk over a storage root that is not empty.
  The files there are hidden, not deleted, until it is unmounted.
- `-start` — enable and start the service. If you omit it, start it yourself:
  `sudo systemctl enable --now applianced`.

## 4. Verify it's serving

```sh
sudo applianced preflight -runtime      # probes the running daemon instead of ports
curl -s 127.0.0.1:8080/v1/health        # -> {"status":"ok"}
sudo applianced inspect                 # dumps the live LIO configuration
```

`preflight -runtime` should print `RESULT: READY.` with `appliance-health` OK. A
`warning` from the daemon shows as `WARN`, and `degraded` as `FATAL`.

### `/health` is not just liveness

Three verdicts, and the middle one is the reason to read the body rather than
only the status code:

| `status` | HTTP | meaning |
| --- | --- | --- |
| `ok` | 200 | serving, and the last check found nothing that rates a warning |
| `warning` | 200 | serving, but something needs attention: **a saved reservation is not in effect, or one in effect was not saved and a restart would lose it, or the check could not tell which** (`pr_unbound`; the text says which), its holder cannot release it (`pr_stranded`), a volume is held offline over its reservation (`pr_held`; see [below](#a-volume-can-be-held-offline-over-its-reservation)), a volume is out of the kernel because a clear is running (`clear_in_progress`) or failed (`withheld_after_failed_clear`), or its backing file is gone (`storage_missing`) or shorter than recorded (`storage_truncated`) |
| `degraded` | 503 | the last attempt to make the kernel match the database failed; see `error` |

The fields that name an object which no host is given for now (`pr_held`,
`clear_in_progress`, `withheld_after_failed_clear`, `storage_missing` and
`storage_truncated`) have only its name, and a volume and a snapshot can share one.
`unavailable` has the same objects with `kind`, `uuid`, `name`, the `condition` that
names it, and for `pr_held` a `detail`. **A program should look for the uuid
there.**

`ok` is not an all-clear. Some conditions are reported without changing the
status, so look for their fields too: `attribute_drift` (the live device or
target differs from what was asked for), `db_backup_failing`, and
`quarantined_volume_dirs`. The reservation state is checked periodically, not
per request; `pr_checked_at` says when.

`warning` is deliberately still 200: the appliance is alive and serving, and a
liveness probe that restarted it would interrupt the volumes that are fine
without restoring the reservation that is not. **Alert on the `status` field,
not only on the status code.** The fencing fields are present on the degraded
response too — so **decode the body on a 503**, rather than treating the status
as an error and discarding it. That is the one response where `pr_unbound` and
`error` matter most, and it is the one a client is most likely to throw away.

### Volumes are thin, and space comes back

A volume's backing file is sparse: a 1 TiB volume costs nothing until something
writes to it, and the appliance will happily hand out more capacity than the
data disk has. **That is overcommit, and running out is your problem to
watch** — `df` on the data disk tells you the truth, not the volume sizes.

Volumes advertise `UNMAP`, so a guest that discards (`fstrim`, `mount -o
discard`, `blkdiscard`) returns the space to the data disk. Two things are
worth knowing:

- **A snapshot shares its parent's blocks.** Discarding a range on one of them
  frees nothing until *every* volume sharing those blocks has discarded it.
  Trimming a clone and seeing `df` not move is correct behaviour, not a leak.
- **Reads of a discarded region return zeros**, but the device does not
  formally promise it (`LBPRZ` is not advertised), so do not rely on discard as
  a way to erase data.

`-no-unmap` turns this off, for a backing filesystem that cannot punch holes.
Volumes are still sparse; they just never shrink.

### Replacing a backing file needs the target offline

The kernel opens a volume's file when it exports the volume and keeps that file
open. If you move another file into its place, initiators go on reading and
writing the old one, and restarting `applianced` does not change that. To
restore a volume's file from a backup:

1. Log every initiator out, then stop `applianced`. The kernel is still
   exporting every volume.
2. Remove the exports with `lish clear`, run as root (`go build -o bin/lish
   ./cmd/lish` builds it as `bin/lish`). This drops every reservation, and only
   the saved ones come back.
3. Put the new file at the same path, with the same size, and start
   `applianced`.

Detaching the volume's last host also closes the file, but it can release a
reservation, as described next.

### Unmapping a reservation holder can release its reservation

`DELETE /v1/volumes/{name}/connections/{host}` for a host that holds a SCSI-3 reservation
can make the kernel release it, and initiators it was fencing can then write
immediately. The exception is an All Registrants reservation, which passes to
another registrant if there is one. Attaching the host again does not bring back
its registration or its reservation, then or after a restart: it has to register
and reserve again. The appliance reads the reservation again after the change. The response's `warning` says `RELEASED` only if it saw
the reservation go, and otherwise that the outcome is not known. The daemon logs
the two as `pr.released` and `pr.release_unproven`.

This is not refused, because an operator must be able to detach a host that may
itself be dead. If the volume is still in use by a cluster, re-establish
fencing before allowing writes.

`PUT`/`PATCH /v1/hosts/{name}/iqns` can do the same thing by a different route: an IQN
that is removed loses its ACL, which is the same kernel path, so removing the
IQN of a reservation holder can release the reservation. It carries the same
`warning` field, on both the success and the failure response. Adding IQNs
cannot release anything and never warns.

### A volume can be held offline over its reservation

The kernel forgets reservations when a volume leaves it, as at a reboot or when
the last host is detached. The appliance loads the saved ones when it brings the
volume up again, and gives the volume to its hosts only if the reservation is
then in force. If it is not, or that cannot be told, **no host gets that
volume**, since one that was fenced off could write to it. Other volumes are
served as usual, and a volume already being served is never taken away.

`pr_held` on `/health` names each such volume until it is released, even if its
hosts are detached meanwhile, and says why: `was not restored`, or `could not tell
whether` it was. A volume with no hosts is not checked until one is attached. The log has
`pr.held` when it starts and `pr.hold_ended` when it ends, with how. The usual
cause is a reservation holder that is not attached as it was, and that the
appliance has no record of detaching.

- **It comes back by itself** if its saved reservation or its hosts change so
  that the reservation can be restored. Otherwise only a restart of the target
  host or of `applianced` tries again, even if the cause was a read that failed
  and would now work. Nothing is retried while `/health` says `degraded`.
- **Attaching a host** is refused with `reservation_held` (409) and not
  recorded, unless the host is the saved holder at its old LUN. That one is
  recorded even if the reservation still does not come back.
- **Detaching hosts does not end it**, and is not taken as an explanation after a
  restart.
- **Removing its saved reservation file does not end it** while `applianced`
  runs. After a restart it does, with nothing to say a reservation was lost, so
  don't: clear the reservation instead.
- **To serve it without the reservation**, take a snapshot first, which works
  while the volume is held:

  ```sh
  curl -sS -w '\n%{http_code}\n' -XPOST 127.0.0.1:8080/v1/snapshots \
    -d '{"name":"db-1-held","source":"db-1"}'
  ```

  Go on only if that printed `201`. `200` means that a snapshot of that name was
  already there and no new one was made. Make sure that no host the reservation
  kept out can still write, then clear it:

  ```sh
  curl -sS -w '\n%{http_code}\n' -XPOST \
    127.0.0.1:8080/v1/volumes/db-1/clear-reservation -d '{"confirm":"db-1"}'
  ```

`lish restore` leaves such a volume out too, says why and exits with an error.
It keeps no record of detached hosts. **Do not run `lish save` over your saved
configuration after that**: it saves what is in the kernel, without the volumes
left out. To serve the volume anyway, remove `pr/aptpl_<wwn>` under the
directory in `/sys/kernel/config/target/dbroot`, normally `/var/target`, and
restore again. Before removing `pr/aptpl_<wwn>` by hand, take a snapshot or copy
of the backing file, and make sure no host the reservation kept out can still
write, as for a clear.

`lish restore`, `lish apply` and `create` in the `lish` shell refuse if the `pr`
directory is missing, because what holds it may not be mounted. On a new host,
where no volume has had a reservation, `applianced setup-system` makes it.
Without `applianced`, make it by hand, as root, with `target_core_mod` loaded:

```sh
mkdir -p "$(cat /sys/kernel/config/target/dbroot)/pr"
```

### Known gaps in reservations

In these cases a host that should be fenced off may be able to write. The `pr`
directory is the one under the path in `/sys/kernel/config/target/dbroot`,
normally `/var/target`.

| what can happen | on `/health`? | what to do |
|---|---|---|
| The filesystem of the `pr` directory has no synchronous flag (`chattr +S`), which the appliance sets because the kernel does not sync what it saves. After a crash or power cut the saved reservations can then be older than the last change. The same goes for a copy of the `pr` directory restored from a backup, on any filesystem. | no; the log has `pr.store_not_synchronous` at each start | keep the directory on ext4 or XFS. Otherwise read the keys and the reservation from a host (`sg_persist -k`, `-r`) before letting I/O resume |
| The kernel cannot save a change, and may still report success to the host. The older saved copy applies after a reboot. | usually, as `pr_unbound`, but not after the reboot. Never if the first save failed | make the `pr` directory writable, then register a host again with APTPL set, before any restart |
| A saved file is deleted while `applianced` is not running, or while the volume is held and `applianced` then restarts. Nothing is left to say that there was a reservation. | no | do not delete saved files; clear the reservation instead |
| A host registers **or unregisters** without APTPL on a volume whose `force_pr_aptpl` is not set. The kernel then discards the saved copy for every host, so nothing is restored after a reboot. The appliance sets it on every volume, but it can't on one that is in use during an upgrade, until the reboot. `lish` sets it only if the configuration does. | `attribute_drift` names the volume | reboot as in [Upgrading](#8-upgrading), or set APTPL (`sg_persist --param-aptpl`) on every registration, including removals |
| A volume's device in the kernel is replaced because it doesn't match the database, and a host registers on it between the check that nobody has and its removal. The window is very short. | no | read the keys from the host and register again |
| `lish apply` or `lish restore` takes a volume away from several hosts at once, and the target stays up. A write that a fenced host sent just before can still land after the reservation ended (seen in 4 of 40 tries). `lish clear` and the appliance's detach are not affected. | no | stop I/O to the volume first |
| With `lish`, a registered host is unmapped and mapped again, and has not registered since. A restore after a reboot registers it again. The appliance keeps a record of this and does not. | no | have the host unregister before it is unmapped |
| A volume that is already being served has lost its reservation. It stays online. | `pr_unbound` | fence the hosts another way, then reserve again |

## 5. Create and export a volume (REST API)

The REST API listens on `127.0.0.1:8080` by default. **It is unauthenticated —
keep it on a trusted interface** (change with `applianced serve -listen`).

Every path is served under `/v1`. Unversioned paths are not served; they answer
404 with a pointer, so an old client fails loudly rather than mysteriously.

| Method & path | Purpose |
|---|---|
| `GET /v1/health` | liveness **and fencing state** — see below |
| `GET /v1/target` | target IQN + portals — what an initiator needs, asked once rather than repeated on every connection |
| `PUT /v1/target/portals` | replace the portal set |
| `POST /v1/volumes` | create — body `{"name":"...","size":<bytes>}` |
| `GET /v1/volumes`, `GET /v1/volumes/{name}` | list / get (a uuid works wherever a name does) |
| `PATCH /v1/volumes/{name}` | rename — body `{"name":"..."}` |
| `DELETE /v1/volumes/{name}` | delete |
| `POST /v1/volumes/{name}/resize` | grow |
| `POST /v1/{volumes\|snapshots}/{name}/clear-reservation` | **drop every reservation and registration**, live and saved — body `{"confirm":"<its name>"}`; its hosts lose the device briefly |
| `POST /v1/snapshots` | snapshot — body `{"name":"...","source":"<volume>"}` |
| `GET /v1/snapshots`, `GET /v1/snapshots/{name}` | list / get |
| `POST /v1/{volumes\|snapshots}/{name}/connections` | export — body `{"host":"...","lun":<n>}` |
| `DELETE /v1/{volumes\|snapshots}/{name}/connections/{host}` | unexport — **may release a reservation** |
| `GET /v1/connections` | list — filter with `?object=`, `?object_kind=`, `?host=` |
| `POST /v1/hosts` | register — body `{"name":"...","iqns":["<iqn>", ...]}`, iqns may be empty |
| `GET /v1/hosts`, `GET /v1/hosts/{name}` | list / get |
| `PATCH /v1/hosts/{name}` | rename |
| `PUT /v1/hosts/{name}/iqns` | replace the binding set |
| `PATCH /v1/hosts/{name}/iqns` | add/remove bindings — body `{"add":[...],"remove":[...]}` |
| `DELETE /v1/hosts/{name}` | delete |

### A request that times out may still have run

The appliance makes one change at a time, so a request can wait for another. If
its client goes away meanwhile, the request is dropped once it is its turn: it
changes nothing, and the log has it with `error_code=request_abandoned`. A change
that has started is always finished. The client can't tell which happened, and the
appliance only sees that a client has gone if the connection was closed. So after a
timeout, look at the state, or repeat the request (but see below about warnings).

### Warnings ride on failures too

`PUT`/`PATCH /v1/hosts/{name}/iqns` and `DELETE …/connections/{host}` can
return a `warning` saying a SCSI-3 reservation was released, or that it could
not be determined whether one was. Treat either as fencing **lost** until you
have verified it.

It is present on the **failure** response as well as the success one, and that
is the case to handle. These operations commit before they reconcile, so the
change can be durable when the error happens: the fence may already be lost
although the call returned an error. **Retrying will not tell you again** — a
repeated disconnect finishes the first one if it can, and carries no warning.
Read `warning` on every response, whatever the status.

### The model

Things have **names you choose**. A name is unique within its kind, and you
address everything by it; the appliance's own UUID keeps working wherever a
name does, so nothing breaks if you stored one.

**Names are yours, and they are reusable.** Deleting an object frees its name;
creating another with that name makes a *different* object with a different
uuid and a different WWN. A name identifies what holds it now, never what held
it before — so if you need to refer to something across a delete, keep its
uuid. So that a kept uuid can never reach something else, a new name cannot
have the form of one.

**Provenance can outlive its subject.** A snapshot records the `source` it was
made from, as a **uuid**, and you may delete that source: the snapshot's bytes
are its own (it is a reflink copy, not a reference), so nothing about it stops
working. `source` then names something that no longer resolves, which is the
honest answer — recording the source's *name* instead would let a later,
unrelated object with that name appear to be the origin. The same applies to a
clone whose snapshot has been deleted. Two consequences worth planning for:

- **Repeat a create with the source's uuid, not its name.** Replaying with the
  uuid keeps working after the source is gone. Replaying with the name cannot
  be matched — the appliance will not guess — and is refused with
  `configuration_mismatch`.
- **Deleting a source frees little space.** A snapshot shares its parent's
  blocks until one of them is written, so the capacity stays accounted for
  until every object sharing those blocks is gone.

**Volumes and snapshots are separate kinds in separate namespaces.** A volume
and a snapshot may both be called `db-1` — they are different things, and
asking for one never returns the other. Where a path does not say which kind it
means, neither do we: `GET /v1/connections?object=db-1` is **refused** while
that name is held by both, and `&object_kind=volume` resolves it. A name may not
be the uuid of another object or host. Databases from older versions can hold
such a name, and a reference that fits both is refused with `invalid_input`. A
*clone* is a volume created from a
snapshot (`{"name":"...","source":"<snapshot>","source_kind":"snapshot"}`),
which is a distinction the appliance can state rather than leave you to infer.

**Renaming is safe while mounted.** An initiator identifies a device by its
WWN, which is derived from the UUID and never moves.

**Repeating a create is safe, and you can tell.** The same name with the same
shape returns what is already there rather than making a second object; a
different shape is refused with `configuration_mismatch`. **`201` means this
call made it, `200` means it was already there** — for volumes, snapshots,
hosts and exports alike, so a controller that cannot tell whether its first
attempt landed can replay it and still distinguish an adoption from a creation.
Capacity is deliberately not compared on a repeat, because an object can be
resized after it is made; compare it yourself if a difference means something
to you. Sizes are at least 1MiB, and a whole
number of the backing store's granularity — 4096 bytes on the file-backed
store, which is the only one today. The error names both numbers, so a caller
does not have to know them in advance.

**You choose the LUN.** The appliance never assigns one — in a cluster the same
volume usually has to appear at the same LUN on every node, and a number picked
per connection cannot promise that. Omitting it is an error, not a guess.

Example — register an initiator, create a 1 GiB volume, and map it at LUN 1:

```sh
# 1. register the initiator by its IQN (find it in the initiator's
#    /etc/iscsi/initiatorname.iscsi on Debian, or /etc/iscsi/initiatorname.iscsi
#    for iscsi-initiator-utils):
curl -s -XPOST 127.0.0.1:8080/v1/hosts   -d '{"name":"node-7","iqns":["iqn.1993-08.org.debian:01:example"]}'
# 2. create a 1 GiB volume:
curl -s -XPOST 127.0.0.1:8080/v1/volumes -d '{"name":"db-1","size":1073741824}'
# 3. map volume -> host at LUN 1, by the names given above:
curl -s -XPOST 127.0.0.1:8080/v1/volumes/db-1/connections -d '{"host":"node-7","lun":1}'
```

> **Azure Linux minimal-os has no `curl`.** Either `tdnf install -y curl`, or
> drive the API with python3 (present by default):
>
> ```python
> import json, urllib.request
> def post(path, obj):
>     r = urllib.request.urlopen("http://127.0.0.1:8080/v1" + path,
>                                data=json.dumps(obj).encode(), timeout=10)
>     return json.load(r)
> h = post("/hosts",   {"name": "node-7", "iqns": ["iqn.1993-08.org.debian:01:example"]})
> v = post("/volumes", {"name": "db-1", "size": 1073741824})
> m = post("/volumes/db-1/connections", {"host": "node-7", "lun": 1})
> print(h["name"], v["name"], m["wwid"])
> ```

## 6. Connect an initiator

On the client host, make its `InitiatorName` match the IQN you registered, then:

```sh
# Debian: sudo apt-get install -y open-iscsi
# Azure Linux: sudo tdnf install -y iscsi-initiator-utils
# Discovery prints the target's name; do not assume one.
sudo iscsiadm -m discovery -t st -p <APPLIANCE_IP>
sudo iscsiadm -m node -T <TARGET_IQN> -p <APPLIANCE_IP> --login
lsblk    # the mapped volume appears as /dev/sdX with the volume's wwid
```

The appliance reports the same name as `target_iqn`; ask it on the appliance
itself, because the REST API listens on loopback by default:

```sh
curl -s 127.0.0.1:8080/v1/target
```

**There is no fixed target IQN to hardcode** — see below.

## The appliance's name, and cloning one

**One appliance is one target with one IQN.** Two targets means two appliances:
two machines, each with its own identity, portals and volumes, sharing nothing.

**The name is generated, once, and then recorded.** On its first start the
appliance derives `iqn.2026-01.dev.glitr:<machine-id>` from `/etc/machine-id`
and writes it into its database. There is deliberately no shared default:
two appliances installed from the same image and unit file would otherwise both
answer to one name, and an initiator offered two targets with the same IQN does
not report a conflict — it treats them as one.

Pass `applianced serve -iqn <name>` to choose your own. It is honoured on the
**first** start only. After that the record wins and the flag is reported as
ignored (`iqn_flag_ignored` on `/health`), because renaming a live target
destroys it: the reconciler removes the one the kernel has and builds another,
taking every session and every persistent reservation with it.

An appliance upgraded from a build that predates this keeps the name it is
already serving, rather than being renamed out from under its initiators.

### Cloning the VM

Copying an appliance copies its identity — and its volumes' WWNs, which is the
more dangerous half: an initiator identifies a *device* by its WWN, and
multipath gathers same-WWN devices into one path set rather than reporting a
conflict.

So a copied appliance **refuses to start**. It notices that the machine ID
recorded in its database is not this machine's, says so, and stops. Resolve it
deliberately:

```sh
sudo systemctl stop applianced
# keep the volumes; every one gets a NEW wwn so this appliance cannot
# collide with the one it was copied from:
sudo applianced reinit -root /var/lib/glitr -adopt
# ...or start empty, setting the existing volumes aside rather than deleting:
sudo applianced reinit -root /var/lib/glitr -wipe
sudo systemctl start applianced
```

Neither is the default: the two answers are opposites and both concern
somebody's data. Both take a new identity (add `-iqn` to choose it rather than
derive it) and clear the recorded portals, since those describe the machine and
a clone is on different hardware.

Stopping the service does not stop the kernel serving what was exported, so
`reinit` refuses while any volume is still live. A copy that has refused to
start since it booted has none. Otherwise run `lish clear`, which removes every
LIO target on the host, or `systemctl disable applianced` and reboot, then
enable it again afterwards.

This depends on the clone having a different `/etc/machine-id`. Preparing an
image the usual way — truncating that file so systemd regenerates it at first
boot — is what makes each copy detectable. A host with no machine ID at all
still works, but cannot have its clones detected and must be given `-iqn`.

## 7. Reboot persistence

After `setup-system`, everything survives a reboot with **no manual steps**:
`modules-load.d` reloads the LIO modules, `fstab` remounts the data disk, the
systemd unit auto-starts `applianced`, and `applianced` recreates the (volatile,
cleared-every-boot) `configfs` iSCSI fabric and **replays the volumes and
exports in its on-disk database**, except a volume
[held over its reservation](#a-volume-can-be-held-offline-over-its-reservation).
Verified on both Debian and Azure Linux.

SCSI-3 reservations survive too, if the directory the kernel saves them in
does: `pr` under the path in `/sys/kernel/config/target/dbroot`, normally
`/var/target`. It must be on
persistent storage and mounted before `applianced` starts. The appliance puts
an identifier in it, `glitr_store_id`, and **refuses to start** if that is
missing or different later, since an empty directory would otherwise read as
"nothing was reserved". It also refuses if its database has volumes but no
record of that identifier, as before the first start of a version that keeps
one, and the directory is missing. Mount or restore the directory. If it is gone
for good and nothing relies on those reservations, make it, and clear the
`pr_store` field in `appliance.json` if it is there.

After an unclean stop, see also the
[known gaps](#known-gaps-in-reservations).

> The service is intentionally **not** ordered after `network-online.target`:
> the daemon binds wildcard addresses (`0.0.0.0:3260` + the REST listener), so it
> must not be held hostage to a NIC that never comes online.

## 8. Upgrading

**Reboot the target host with the upgrade.** Restarting only the daemon leaves
the volumes in the kernel as the older build made them:

- An older build that was interrupted while it brought a volume up leaves no
  sign of it, so a volume that lacks its reservation passes for one in service.
- `force_pr_aptpl`, which has every reservation saved, can't be set on a volume in
  use. `/health` lists it under `attribute_drift` until the reboot.

Older builds also did not record which hosts were detached on purpose, so a
volume whose reservation holder was detached under one is held at its next
reboot or first attach. To find such volumes while nothing depends on them:

1. Check `/health` for `pr_unbound` and settle each entry: have a host register
   with APTPL set and reserve again, or clear the reservation if nothing relies
   on it. A volume with no host attached is not listed.
2. Stop client I/O and let what is in flight finish.
3. Stop `applianced`, replace the binary and reboot.
4. Check `/health` for `pr_held` and `pr_unbound`, and settle what it names.
5. Let I/O resume.

## Distro differences

| | Debian 13 | Azure Linux 3.0 |
|---|---|---|
| package manager | `apt-get` | `tdnf` |
| LIO target modules | stock kernel (`linux-image-*`) | stock `kernel` package |
| `mkfs.xfs` package | `xfsprogs` | `xfsprogs` |
| iSCSI initiator package | `open-iscsi` | `iscsi-initiator-utils` |
| `targetcli` present? | yes — `setup-system` masks its units | not packaged (nothing to mask) |
| `curl` preinstalled? | yes | **no** on minimal-os (use python3 / `tdnf install curl`) |
| `configfs` auto-mounts? | yes | yes |

`setup-system` handles these differences automatically; the table is for your
awareness when driving the box by hand.

## Building a test VM

You need a Linux VM (or bare-metal host) per the Requirements above, with a
second disk for volume storage. Nothing here is fussy about how you make one:
any image that boots, takes an ssh key and can be given a spare virtio disk
will do.

Two notes that cost real time if you meet them cold:

- **Debian** — use the **genericcloud** qcow2 with cloud-init to inject a user
  and ssh key, and attach the second virtio disk as the data disk.

- **Azure Linux 3.0** — it publishes **no** directly-bootable cloud image. What
  is on MCR (`azurelinux/3.0/image/minimal-os`) is an OCI-wrapped bare
  `image.vhdx` that is the *input to the Azure Linux Image Customizer*, not a
  runnable VM: no ssh, no cloud-init, no login, and a ~490 MB root that fills
  up if you install much into it. Run the official `imagecustomizer` container
  over it to bake in ssh, a login, `console=ttyS0`, DHCP and a grown root, then
  boot the result with OVMF UEFI + virtio. Regenerating the initramfs there is
  host-only by default, so include the virtio drivers or it will not find its
  own root disk.

## Troubleshooting

- **Snapshots don't work** — the storage root's filesystem probably does not
  support `FICLONE`. Check it with `findmnt -T /var/lib/glitr`; XFS must also
  show `reflink=1` in `xfs_info`. Moving to a data disk means moving the existing
  data: with the service stopped, copy the storage root onto the new XFS
  filesystem, then mount that at the storage root. Running `setup-system
  -data-disk` over a storage root in use does not copy anything, and refuses.
- **`applianced` won't start after reboot** — check `systemctl status applianced`
  and `journalctl -u applianced -b`. The unit is deliberately not tied to
  `network-online.target`; if you re-add that dependency, a NIC that never comes
  online will hang startup.
- **(qemu `-netdev socket` labs) initiator can't reach the target after the
  target reboots** — the socket L2 link drops (ARP goes `INCOMPLETE`); bounce the
  *initiator* VM to reconnect it. This is a lab artifact, not the appliance.
- **ssh "Connection timed out during banner exchange" into a qemu user-net VM** —
  `sshd` is hanging on reverse DNS of the SLiRP client; set `UseDNS no` in
  `sshd_config`.
