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

Mesh adds a drop-in with `WakeOnLan=magic` to the file that applies to the card. It
copies nothing. systemd reads such drop-ins from version 248 on. On older versions
Mesh writes nothing and says that waking lasts until the next restart.

A drop-in applies to every card its file matches. Mesh names the other cards that
can wake. A match on the MAC address would need a file of its own again, which is
the problem this removes.

The file of earlier versions may be the only reason why a card has its present
name. Mesh removes it only when all of this holds:

- systemd says that the card gets the name it has now without the file;
- the file holds only what Mesh wrote, or what the files behind it say as well.

systemd answers for a running card with the name it already has. Mesh therefore
asks in a private mount namespace. The old file is hidden there and the card looks
as the kernel names it at boot. The question is `udevadm test-builtin`, which
changes nothing from version 256 on. Before that it applies the settings, so Mesh
does not ask and leaves the file.

The drop-in is written before the old file goes. An interrupted run leaves waking
on, and the next run completes it.

## Rejected

- A systemd unit that sets the card with `ethtool` at boot. It needs a program that
  many machines lack, and it misses a card that is plugged in again.
- Reading `.link` files in Mesh to find the one that applies. It would have to
  repeat systemd's matching, its search order and its syntax.

## Not covered

The behavior at boot is systemd's own answer on version 262. It was not checked with
a restart.
