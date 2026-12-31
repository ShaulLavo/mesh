# Keep a network card's name when waking is stored

Status: Implemented in [#658](https://github.com/ShaulLavo/mesh/pull/658), on top of
main at `d23b5cbb`.

## What is wrong today, and for whom

This concerns Linux machines with a wired card on which `mesh wake allow` ran.

`mesh wake allow` writes `/etc/systemd/network/90-mesh-wake.link`. systemd applies
only the first `.link` file that matches a card, so this file replaces the one that
names the card. Mesh copies the `[Link]` settings of that file, but not its drop-ins,
and not what changes there later.

[#665](https://github.com/ShaulLavo/mesh/pull/665), released in v0.1.374, stopped the
worst case: a second `allow` no longer writes a file without `NamePolicy=`. The rest
remains. A naming rule in a drop-in is lost at the next restart. The file changes come
after the card, so a failure in between leaves the two apart. `deny` deletes the file
even when the card's name depends on it, and it stops with the file gone and the card
on when the driver fails.

## What the branch solves

- Mesh adds a drop-in with only `WakeOnLan=` to the active `.link` file. It never
  replaces, hides or removes a file that it didn't write, also not its old one.
- Mesh doesn't calculate what systemd makes of all files. It names the other files
  that have a say and says that it can't tell what a restart brings.
- `allow` writes its file first and changes the card last. A new file that is in the way
  stops it, and the card stays as it was.
- `deny` finds every card its files reach, reads each one back, and fails when a card
  stays on or the outcome after a restart is open.

[ADR 015](../../docs/adr/015-wake-setting-in-a-link-drop-in.md) has the reasons.

## Open findings

The first three are from the last review of `5625b195`. The other two were found by
reading the code for this plan and have no test yet.

1. `deny` turns the cards off before it looks at the files again. If a driver fails on
   one card, it returns without that look. Cards that are off already are not put
   back, and the new file isn't named.
2. A drop-in that only needed a reload counts as changed. If the next file is in the
   way, the cards stay off although no file has changed.
3. `exists` takes every error for "not there". If a normal user can't read
   `99-default.link.d`, `LeftSettings` says that nothing is left. Without a wired card
   in use, `deny` then succeeds and leaves `WakeOnLan=magic` in place.
4. More lookups hide errors. `wakeable` drops a card when its driver reports any error.
   `Disarm` takes a failed list of interfaces for a missing card. `armWake` in
   `internal/cli` takes every failed search for "no wired card".
5. `Disarm` ends with `Inspect`, which fails for a card without wake support. `deny`
   now passes that error on, so it always fails on such a machine.

The last review of #665 left two rare points to cover here:

6. A driver accepts the request but doesn't keep it, and writing the file fails too. The
   error then says that waking is on. Read the card back before an error says so.
7. A `MACAddress=` line can list several addresses. Mesh compares the whole line with one
   address, so no card matches. Compare each address, and never drop the others.

Checking the plan against the code found two more:

8. `store` moves Mesh's drop-in aside before the new one is written. If the write then
   fails, for example on a full disk, the drop-in is gone while the cards still wake.
   With the files first this matters, because the next run can't find those cards.
9. `allow` returns the note "waking is on now" together with an error from the card.
10. Without `udevadm`, both the question for a card's file and the reload count as done.
    `deny` then finds no other card, removes the drop-in and with it the record.
11. The file of v0.1.374 is there, but the machine hasn't restarted since. udev still
    names `99-default.link` for the card. If that card isn't in use, `deny` doesn't
    find it and still says that waking is off now.

## Design

Findings 1 and 2 exist only because `deny` changes the cards first and may have to put
them back. So `deny` gets the order that `allow` has: files first, cards last.

1. **Look.** Find the files, then the cards they reach. Any error stops here, before
   anything has changed.
2. **Store `off`.** Look at each file again right before its change, then write
   `WakeOnLan=off` into Mesh's drop-in, also where the drop-in could be removed. Reload
   udev once, after the last file. If a new file is in the way, a write fails or udev
   doesn't reload, stop. No card has changed. The error says so, and names the files
   that already say `off`.
3. **Turn the cards off** and read each one back. Try all of them. A failure is an error
   that says for each card what was read. The files keep saying `off`.
4. **Clean up** when every card is off. Look again, and remove Mesh's drop-in where
   nothing else has a say. Where something has, `off` stays, and the error names it.
   This look alone decides, so a file that is new since step 1 needs no extra rule.

Nothing is ever put back on a card. `undo`, the collecting in `turnOffAll` and the
`changed` flag go away, and so does putting a drop-in back after a failed reload.

Step 2 must not remove a drop-in right away. Mesh's drop-ins are the only record of
the other cards, so the next run wouldn't find a card that failed.

Step 4 doesn't reload udev. Until udev reads the files again by itself, it goes on with
`off`, and that is what `deny` is for. A step that can fail is gone, and with it the
only case where a repeated run would find nothing left to repeat.

**What a repeated run needs:** each of Mesh's drop-ins in `/etc/systemd/network`, with
`magic` or `off`, the old `90-mesh-wake.link`, and the file that udev recorded for the
card in use. udev's record then gives every card of these files. For the old file,
a card also counts when a `MACAddress=` line of the file lists its address (finding
11). A comment doesn't count. The line may list several.

**A card that udev is still setting up** has a record without its file. Both commands
stop then, before anything has changed. A finished record has `USEC_INITIALIZED` and no
`ID_PROCESSING`.

**Without `udevadm`** there is no record to ask. If any of these files is there, `deny`
stops before it changes anything (finding 10). Without such a file it turns off the
card in use. `allow` stores nothing then and says that it can't tell what a restart brings.

**Writing a drop-in** never leaves a moment without one (finding 8). The new text is
complete and on the disk in a temporary file first. The last look at the other
directories comes after that, right before the change. Where nothing is, that file gets the name with
`RENAME_NOREPLACE`. Where Mesh's drop-in is, the two change places with
`RENAME_EXCHANGE`, and Mesh compares what it got. If that isn't Mesh's, they change
places again and the command stops. Removing keeps the way it has: move aside, compare,
delete. All cards are off by then.

**Which cards.** The listing doesn't ask a driver any more. It names every wired card
with hardware behind it. What udev recorded decides which of them belong to the files.
So the driver of a card that has nothing to do with Mesh can't stop a command, and an
error of one that does belongs to step 3, where the other cards still get turned off.
A card without wake support counts as off.

**A card that isn't found.** One case has no record: `allow` could store nothing, for
example on systemd 247, and the card isn't in use when `deny` runs. Mesh can't find
that card. `deny` says that a card that was allowed earlier may wake until the next
restart. "No card with this MAC" becomes an error of its own.

**No wired card in use** is only what `Discover` calls `ErrNoLAN` or
`ErrUnsupportedNIC`. Any other failed search is an error. `allow` stops with it before
the permission exists. `deny` has already revoked the permission. It still does the
step with root rights for what the files say, and then fails with the search's error.

**Errors:** a lookup returns "not there" only for `ENOENT` and `ENOTDIR`. Every other
error goes up. `exists`, `locate`, the check for a linked drop-in directory and the
listing of cards return errors. `LeftSettings` stays true on an error, so that the step
with root rights looks and reports.

`allow` keeps its order and sets the card to magic packets only, as main does. The card
is read back before anything is said about it, whether or not the driver reported an
error (finding 6). If the card isn't on then, the error says what was read. Only when
this run left a drop-in with `magic`, which it doesn't on systemd 247, without an active
file or beside a foreign one, the error also says so and names `mesh wake deny` as the
way back. A failed reload gets the same words. The notes that say "waking is on now"
are only returned when it is.

A card with SecureOn wants a password that Mesh doesn't send. It counts as on for `allow`
only when it takes a plain magic packet, and as off for `deny` only without both modes.
Other modes may stay on: they add to what wakes the machine.

After the card, `allow` asks the daemon to save the permission. If that fails, the card
is on already. The error says so, says that the permission isn't confirmed, and names
both ways on: `mesh wake allow` again, or `mesh wake deny`. The notes about the next
restart are printed then as well.

What `deny` says about now names the cards it read back. When it found none, it says
that, and not that waking is off.

`Inspect` runs once, before the first change. The last `Inspect` of `Arm` and of
`Disarm` goes away: every card was read back by then, and a failure there would report
an error after all work was done.

Finding 7 ends with the code that compared the whole line. Nothing copies a `.link` file
any more, and `Persisted` goes with it.

### Threat model and non-goals

Covered: another file for the card, also one that someone saves while Mesh works; a
driver that fails, refuses or ignores a request; udev that doesn't answer; a directory
that can't be read; a full disk; a command that is stopped between two steps.

Not covered: another process with root rights that works against Mesh; two wake
commands at the same moment; a power cut before the disk has the new file; what other
programs do to the card after boot. A file that someone saves in the instant before
Mesh's exchange goes back to its place, and the command has to run again. If Mesh is
also killed between those two system calls, that file stays beside it as
`.mesh-wake-…`. This takes a save and a kill within microseconds of each other, so it
gets no recovery of its own.

### Prior art

- `systemd.link(5)`: drop-ins for `.link` files since 248, and the first file of a name
  wins across the directories. This is the whole mechanism.
- `networkctl edit --drop-in` writes the same kind of file, but opens an editor, and
  `networkctl` can be missing where systemd-networkd is packaged on its own.
- NetworkManager (`802-3-ethernet.wake-on-lan`) and TLP (`WOL_DISABLE`) hold the setting
  for their own users. Mesh can't rely on either being there.
- Mesh's own file editing (`internal/daemon/files_write.go`) exchanges, compares and
  puts back in the same way. The order of steps is taken from there. The code isn't
  shared, because it carries the daemon's rules for open files and a fallback for file
  systems without the exchange, which would be wrong here.
- `ethtool -s` in a unit at boot is the common recipe. ADR 015 says why not.

## What can be kept

Later commits rework the earlier ones, so start from the head of the branch.

| Part | From | Keep |
| --- | --- | --- |
| `link_store_linux.go`: create, move aside, compare | `1a60f133` | yes, but `store` exchanges the files and no longer reloads |
| `udev_linux.go`: version, recorded file, reload, ten seconds | `9b0b1230`, `04ed5d56`, `eb2e7f6c` | as it is, but not `wakeable` |
| `look`, `findings`, the notes for both commands | `1a60f133`, `3c6dabe7` | as they are, apart from the errors |
| `pathsIn`, `dropIns`, `stillFree`, `allow` with the card last | `5d6b8952` | as they are, apart from the errors |
| `undo` in `clearWOL` and `turnOffAll`, `storeDenied` | `5d6b8952` | no |
| Commands and their messages in `internal/cli` | `9b0b1230`, `eb26fe6c`, `04ed5d56`, `1a60f133`, `895b5b21` | as they are, but not the search in `armWake` |
| `controlCard`, `listInterfaces` and the tests with the whole command line | #665, on main | the stand-ins yes; the tests move to the drop-in |
| `setWOL` for a card that is already on; both power sources on macOS | #665, on main | yes |
| ADR 015 and the guide | `1a60f133` | yes, but the ADR still says that `deny` changes the cards first |

The tests with `linkMachine` stay, except where they expect a card to be put back.

## Checks

- One table for `deny`: a failure at each step, for each card and file, then a repeat.
  After the failure the message agrees with the files and the cards. The repeated run
  ends with every card off. Mesh's files are gone, or say `off` where another file has
  a say.
- The three reviewed cases: a failing card together with a new file, a repeated `deny`
  with `off` already stored, and an unreadable or looping drop-in directory without a
  card in use.
- A full disk while `magic` becomes `off`: the drop-in still says `magic`.
- `deny` without `udevadm` while a drop-in is there, then again with it.
- `deny` on Wi-Fi with the file of v0.1.374, before the first restart: with several
  addresses in the line, and with another card's address in a comment.
- `allow` when the daemon can't save the permission, with and without a stored drop-in.
- `allow` with a card that doesn't stay on, with and without a stored drop-in: the
  error mentions the drop-in only when it is there.
- A driver that reports success and keeps the old value, and one that reports an error
  and has changed it, for both commands.
- A card without wake support, and a driver error of a card that isn't Mesh's.
- The installed commands in a disposable virtual machine with a card that supports
  waking, never on one of our machines: `allow` twice, restart, then the card has its
  name and wakes. `deny`, restart, and it doesn't. Once more with the file of v0.1.374
  in place, and once with a naming rule in a drop-in.
