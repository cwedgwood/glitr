# Release notes

A correctness release. **If you use SCSI-3 persistent reservations, update.** Before it, a host could write to a volume
that a reservation should have kept it from, for example after a crash of the target or while a target was taken down.

## Upgrading

Stop I/O, let the hosts settle, upgrade, **reboot the target**, then resume. Restarting the service isn't enough: volumes
in use can't take the setting that makes the kernel save every reservation.

## REST API and `applianceclient`: compatible

Nothing was removed. New: `pr_held` and `unavailable` in `/health`, and the error codes `reservation_held`,
`method_not_allowed` and `request_abandoned`.

`unavailable` says by kind and uuid which objects no host is given, because a volume and a snapshot can have the same
name.

A request whose client has gone away no longer runs once it is its turn. Before, a delete could run after the client was
told that it failed, and an attach after a later detach.

## Now refused

- A volume whose saved reservation can't be shown to be in force stays offline, and connecting it can answer 409
  `reservation_held`. It returns by itself when the doubt clears; otherwise take a snapshot and clear the reservation.
- `applianced` doesn't start if the directory of saved reservations is missing or is another one.
- `applianced setup-system` doesn't format a disk that isn't blank without `-force`.
- `lish` needs a serial for each backstore in a saved configuration, and doesn't make the directory of saved
  reservations: on a new host, make it once (see `lish help`).

## Go packages: some source changes

- `lio`: saved reservations are read by `ReadSavedReservations` and given to `SetSavedReservations` (was
  `SetAPTPLRecords`). `StrandedReservations` returns a list. `ReservationHolder` is gone: use `PRState`. So are
  `ParseRegisteredISIDs`, `ParseSessionISID`, `StrandReport` and `UndecidedStrand`. Each backstore needs a serial of its own.
- `appliance`: `Get` and `GetHost` return an error instead of a bool. `Healthy` and `PRUnbound` are gone: use
  `HealthSnapshot`. `APTPLPath` is now in `lio`; `APTPLProvider` and `ParseAPTPL` are gone.
- `applianceclient`: nothing removed. Every call but `List` refuses an empty kind, which used to mean a volume, and only a
  GET follows redirects.
- `setup`: `Distro`, `Detect` and `Severity` are gone, and `Report` is a list of checks.
- `lish`: `VerbMutates` is gone.
- `storage.Store.Exists` and `configfs.FS.ReadLink` are gone. `scsi.Device.Unregister` also takes whether to save (APTPL).

## Known gaps

See "Known gaps in reservations" in `INSTALLATION.md`.
