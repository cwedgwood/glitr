# lio — Go library for the Linux LIO iSCSI target

A **stateless, declarative** Go library that manages the Linux kernel
LIO target directly through **configfs** (`/sys/kernel/config/target`),
replacing `targetcli`/`rtslib` for the operations we need. It keeps no
state of its own: the caller supplies the desired config and the backing
files, and the kernel's tree is the only record of what is live.

## Package layout

```
lio/
  model.go       kernel object types: Backstore, Target, TPG, Portal, LUN, ACL, MappedLUN
  validate.go    checks of a config, before anything is changed
  paths.go       object → configfs path
  config.go      Manager: Apply, Remove, Discover
  sync.go        Sync: Apply, then remove what the config lacks
  delta.go       Diff and ApplyDelta: only what changed between two configs
  backstore.go   backstores (fileio, iblock) and their attributes
  iscsi.go       targets, TPGs, portals, LUNs, ACLs
  removal.go     removal of one LUN, mapped LUN, ACL
  saved.go       reads the SCSI-3 reservations that the kernel saved
  savedir.go     prepares the directory where it saves them
  hold.go        holds back a volume until its reservation is in force
  pr.go          reads the live reservation state
  prcheck.go     compares it with what was saved
  errors.go      error categories (Kind)
  livetest/      tests on a real kernel
  configfs/      filesystem operations on configfs (no LIO logic)
  configfs/configfstest/  makes it work on a plain directory, for tests
```

## Model → configfs

| object     | configfs path                                            |
|------------|----------------------------------------------------------|
| Backstore  | `core/<plugin>_<hba>/<name>`                             |
| Target     | `iscsi/<iqn>`                                            |
| TPG        | `iscsi/<iqn>/tpgt_<tag>`                                 |
| Portal     | `.../tpgt_<tag>/np/<ip>:<port>`                          |
| LUN        | `.../tpgt_<tag>/lun/lun_<n>` → symlink to the backstore  |
| ACL        | `.../tpgt_<tag>/acls/<initiator-iqn>`                    |
| MappedLUN  | `.../acls/<iqn>/lun_<n>` → symlink to the TPG LUN        |

## Usage

```go
m := lio.New(configfs.Default())

cfg := lio.Config{
    Backstores: []lio.Backstore{{Type: lio.FileIO, HBA: 0, Name: "test0",
        Dev: "/var/lib/glitr/test0.img", WWN: "0123456789abcdef"}},
    Targets: []lio.Target{{IQN: "iqn.2026-01.dev.glitr:target", TPGs: []lio.TPG{{
        Tag: 1, Enable: true,
        Portals: []lio.Portal{{IP: netip.MustParseAddr("10.10.0.1"), Port: 3260}},
        LUNs:    []lio.LUN{{Index: 0, Backstore: "test0"}},
        ACLs:    []lio.ACL{{InitiatorIQN: "iqn.2026-01.dev.glitr:initiator",
            MappedLUNs: []lio.MappedLUN{{Index: 0, TPGLUN: 0}}}},
    }}}},
}

rep, err := m.Apply(cfg)   // create/update in dependency order, idempotent
cur, err := m.Discover()   // reconstruct live state
_,   err  = m.Remove(cfg)  // reverse-order teardown
```

`Sync` is `Apply` that also removes every live object the config doesn't
have. `Diff` and `ApplyDelta` do the same for a small change without
visiting the whole tree. `Diff` says if a change needs a `Sync`, and
`ApplyDelta` returns `ErrStaleScope` if the tree is not the one it expects.

Guarantees: **create order** is backstore → target → TPG → portal → LUN
→ ACL(+mapped LUN); **delete** is the reverse. Before the first deletion,
every TPG that goes is disabled, and in one that stays every mapped LUN that
goes is made read-only: deleting a reservation holder's mapping ends its
reservation, and the others must not write then. A satisfied config produces
zero changes, and compatible objects are left untouched. What can't be
changed is reported as `KindIncompatible`, or for an attribute of an
exported device in `Report.Drift`. Nothing is rolled back on an error: the
`Report` says what was done, and the next pass finishes the job.

Every backstore needs a serial (`WWN`) that no other has. Initiators
recognise a device by it, and the kernel saves reservations under it.

The library does **not** create backing files/devices: the caller provides
an existing path.

## SCSI-3 persistent reservations

The kernel saves registrations made with APTPL, but it neither loads them
after a reboot nor makes the directory it saves them in. For reservations to
survive:

```go
dbRoot, err := m.DBRoot()
err = lio.PrepareSavedDir(dbRoot) // once: an empty directory says nothing was reserved

m.SetSavedReservations(func(b lio.Backstore) (lio.SavedReservations, error) {
    return lio.ReadSavedReservations(dbRoot, b.WWN)
})
```

- **A volume is not brought up without its saved reservation.** If the saved
  state can't be read, the pass fails. If the reservation isn't seen to be in
  force again, no host can write to the volume: it is in `Report.Held`, and
  the rest of the config is applied. A volume that is already served is left
  alone, unless the pass that created it didn't finish: the next one takes it
  down first and brings it up again.
- **The config must be complete.** A saved registration is restored only with
  its mapping, and not if the mapping is added in a later pass.
- **Leave out what has ended.** The kernel ends a registration when its mapping
  goes, but leaves it in the file. Name such initiators to
  `SavedReservations.Ended`. Otherwise the volume is held for a holder that is
  gone, or an old registration returns when its host is mapped again. Never
  name one that may still be registered, as that would drop its reservation.
- **Set `force_pr_aptpl` to 1** in a backstore's `Attributes`. Without it, one
  registration made without APTPL wipes everyone's saved state.
- **`ErrNotSynchronous`** from `PrepareSavedDir` means that the filesystem lacks
  the synchronous flag, so a crash can undo a reservation change that the
  initiator was told had succeeded.

`VerifyAPTPL` compares what was saved with what is in force, and
`StrandedReservations` finds holders that can no longer use their reservation.

## Error model

Errors are `*lio.Error` with a `Kind`: `not-found`, `invalid-spec`,
`kernel-rejected`, `dependency`, `busy`, `incompatible`, `configfs`.
Use `lio.KindOf(err)` to branch programmatically.

## Testing

- **Unit** (host, no root): `go test ./lio/...` — configfs primitives,
  validation, and discovery against a synthetic configfs tree.
- **Integration** (live kernel, root): `go test ./lio/livetest`. `TestLive` runs
  create → discover → idempotent re-apply → attribute update → remove, and
  `TestLiveSavedReservation` has the kernel restore a saved reservation. They are
  skipped unless `GLITR_LIO_LIVE=1` is set, and change the host's LIO tree, so
  run them on a disposable machine.

The suites that drive real initiators are not in this repository; see the
[top-level README](../README.md#state-honestly).

## Driving the library from a shell

`cmd/lish` is for scripting: `lish apply` and `lish validate` read Config JSON
on stdin, `lish discover` writes it to stdout, and `lish clear` takes no input
and removes every LIO object on the host. `lish apply` is `Sync`, so it also
removes whatever its input does not list. `lish save` and `lish restore` do the
same with a file, and restoring one that does not exist is an error.

`lish apply` and `lish restore` refuse to create a backstore while the directory
the kernel saves reservations in is missing: `pr` under the path in
`/sys/kernel/config/target/dbroot`. An unmounted disk would otherwise look like
nothing was reserved. They can't notice a disk that mounts on `pr` itself, whose
empty mount point is still there, so mount it at a parent. If nothing was ever
reserved on the host, make the directory.

`lish` with no verb is an interactive shell over the live tree.
