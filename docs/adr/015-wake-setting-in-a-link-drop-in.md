# 015. The wake setting lives in a drop-in for the active .link file

## Context

A network card loses its Wake-on-LAN setting at a restart, so `mesh wake allow`
has to store it. systemd applies `.link` files to a card when it appears. Only the
first matching file counts.

Mesh used to write a file of its own that matched the card by its MAC address. It
took the place of the file that applied before, whose settings it copied. The copy
missed drop-ins, continued lines and later changes. A second run copied nothing at
all, because Mesh's own file was the active one by then. Without `NamePolicy=` a
card comes up as `eth0`, and a machine whose network settings name `enp5s0` is then
unreachable.

## Decision

Losing the name of a card is worse than any wake setting that is not as asked. Mesh
writes only the wake setting and leaves every file that could decide a name.

- Mesh adds a drop-in with `WakeOnLan=magic` to the `.link` file that udev recorded
  for the card. It copies nothing. systemd reads such drop-ins from version 248 on.
  On older versions Mesh writes nothing and says that waking ends with the next
  restart.
- Mesh changes or removes a drop-in only if it is a regular file with exactly what
  Mesh writes. Anything else under that name belongs to the user.
- After writing, Mesh reads the file and all its drop-ins in systemd's order. It
  reports that waking lasts only if that is the result.
- The file of earlier versions stays, whatever it holds. `mesh wake deny` puts a
  drop-in with `WakeOnLan=off` beside it.

A drop-in applies to every card its file matches. Mesh names the other cards that
can wake. A match on the MAC address would need a file of its own again, which is
the problem this removes.

`mesh wake deny` turns the cards off before it removes the files, because the files
say which cards are concerned. A failed run can then be repeated in full.

## Rejected

- Removing the old file when systemd says that the card keeps its name. A running
  card can't be asked as if it were booting. systemd compares `OriginalName=` with
  the name the card has now, not with the kernel's name at boot, so it can miss the
  file that would rename the card.
- A systemd unit that sets the card with `ethtool` at boot. It needs a program that
  many machines lack, and it misses a card that is plugged in again.
- Finding the active `.link` file without udev. Mesh would have to repeat all of
  systemd's matching.

## Not covered

- systemd before 248 ignores the drop-in beside the old file. `mesh wake deny` fails
  there and says which line to delete.
- A `.link` file added since the card last appeared can take over at the next
  restart. Mesh sees it when `mesh wake allow` runs after that.
- The behavior at boot was not checked with a restart.
