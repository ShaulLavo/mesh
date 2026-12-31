# Keep a network card's name when waking is stored

Status: Approved for after the next release. Not started. The branch of
[#658](https://github.com/ShaulLavo/mesh/pull/658) has most of the code.

## What is wrong today, and for whom

This concerns Linux machines with a wired card on which `mesh wake allow` ran.

`mesh wake allow` writes `/etc/systemd/network/90-mesh-wake.link`. systemd applies
only the first `.link` file that matches a card, so this file replaces the one that
names the card. Mesh copies the `[Link]` settings of that file, but not its drop-ins.
After a restart, Mesh's own file is the active one. A second `allow`, or `deny` and
then `allow`, copies nothing then, and the new file has no `NamePolicy=`. At the next
restart the card keeps the kernel's name, such as `eth0`. A machine whose network
settings name `enp5s0` can then no longer be reached.

Until this is repaired, don't run `mesh wake allow` a second time on a Linux machine
that is only reachable over the network.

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

[#665](https://github.com/ShaulLavo/mesh/pull/665) repaired the second `allow` on main
until this plan is done. Its last review left two rare points to cover here:

6. A driver accepts the request but doesn't keep it, and writing the file fails too. The
   error then says that waking is on. Read the card back before an error says so.
7. A `MACAddress=` line can list several addresses. Mesh compares the whole line with one
   address, so no card matches. Compare each address, and never drop the others.

## Design

Findings 1 and 2 exist only because `deny` changes the cards first and may have to put
them back. So `deny` gets the order that `allow` has: files first, cards last.

1. **Look.** Find the files, then the cards they reach. Any error stops here, before
   anything has changed.
2. **Store `off`.** Look at each file again right before its change, then write
   `WakeOnLan=off` into Mesh's drop-in, also where the drop-in could be removed. Reload
   udev. If a new file is in the way, stop and name it. The cards are as they were.
3. **Turn the cards off** and read each one back. Try all of them. A failure is an error
   that names the card. The files keep saying `off`.
4. **Clean up** when every card is off. Look again, and remove Mesh's drop-in where
   nothing else has a say. If something new is in the way, `off` stays, and the error
   names it.

Nothing is ever put back on a card. `undo`, the collecting in `turnOffAll` and the
`changed` flag go away, and so does putting a drop-in back after a failed reload.

Step 2 must not remove a drop-in right away. Mesh's drop-ins are the only record of
the other cards, so the next run wouldn't find a card that failed.

**What a repeated run needs:** each of Mesh's drop-ins in `/etc/systemd/network`, with
`magic` or `off`, the old `90-mesh-wake.link`, and the file that udev recorded for the
card in use. udev's record then gives every card of these files.

One case has no record: `allow` could store nothing, for example on systemd 247, and
the card isn't in use when `deny` runs. Mesh can't find that card. `deny` has to say
that a card that was allowed earlier may wake until the next restart.

**Errors:** a lookup returns "not there" only for `ENOENT` and `ENOTDIR`. Every other
error goes up. `exists`, `locate`, the check for a linked drop-in directory and
`wakeable` return errors. `LeftSettings` stays true on an error, so that the step with
root rights looks and reports. "No card with this MAC" and "no wired card in use"
become errors of their own, and only these two count as missing. A card without wake
support counts as off, also in the last `Inspect`.

`allow` keeps its order. If its last step fails, the drop-in already says `magic`.
The error has to say so and name `mesh wake deny` as the way back.

## What can be kept

Later commits rework the earlier ones, so start from the head of the branch.

| Part | From | Keep |
| --- | --- | --- |
| `link_store_linux.go`: create, move aside, compare | `1a60f133` | as it is, but `store` no longer puts a removal back |
| `udev_linux.go`: version, recorded file, reload, ten seconds | `9b0b1230`, `04ed5d56`, `eb2e7f6c` | as it is, but not `wakeable` |
| `look`, `findings`, the notes for both commands | `1a60f133`, `3c6dabe7` | as they are, apart from the errors |
| `pathsIn`, `dropIns`, `stillFree`, `allow` with the card last | `5d6b8952` | as they are, apart from the errors |
| `undo` in `clearWOL` and `turnOffAll`, `storeDenied` | `5d6b8952` | no |
| Commands and their messages in `internal/cli` | `9b0b1230`, `eb26fe6c`, `04ed5d56`, `1a60f133`, `895b5b21` | as they are, but not the search in `armWake` |
| ADR 015 and the guide | `1a60f133` | yes, but the ADR still says that `deny` changes the cards first |

The tests with `linkMachine` stay, except where they expect a card to be put back.

## Checks

- One table for `deny`: stop at each step, for each card and file, then repeat. The
  repeated run ends with every card off. Mesh's files are gone, or say `off` where
  another file has a say.
- The three reviewed cases: a failing card together with a new file, a repeated `deny`
  with `off` already stored, and an unreadable or looping drop-in directory without a
  card in use.
- A card without wake support, and a driver error while the cards are listed.
- A restart on a machine with a console: `allow` twice, restart, and the card has its
  name and wakes. This has never been tried.
