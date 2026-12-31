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

Losing the name of a card is worse than a wake setting that is not as asked. Mesh
writes only the wake setting, and it never replaces, hides or removes a file that it
did not write.

- Mesh adds a drop-in with `WakeOnLan=magic` to the `.link` file that udev recorded
  for the card. It copies nothing. systemd reads such drop-ins from version 248 on.
  On older versions Mesh writes nothing and says that waking ends with the next
  restart.
- Mesh does not calculate what systemd makes of all files. It asks one question: does
  another file for the card mention `WakeOnLan`, or lie in `/run`? If so, Mesh names
  the files and says that it can't tell what a restart brings. `mesh wake deny` then
  fails, so that a script notices.
- A file under the name of Mesh's drop-in that is not Mesh's, in any of systemd's
  directories, stops Mesh from writing. systemd reads only the first file of a name,
  so a new one in `/etc` could hide the setting that names the card.
- Mesh creates files only where none is. Before it replaces or deletes its own,
  it moves the file aside and compares the bytes. A file that was saved in the meantime goes back.
- The file of earlier versions stays, whatever it holds. `mesh wake deny` puts a
  drop-in with `WakeOnLan=off` beside it.

A drop-in applies to every card its file matches. Mesh names the other cards.
A match on the MAC address would need a file of its own again, which is
the problem this removes.

Both commands change the files first and the card last. A failure on the way leaves the
card as it was, and Mesh never has to put a card's old setting back.

`mesh wake deny` stores `WakeOnLan=off` before it turns the cards off, and removes the
drop-ins only when every card was read back as off. Until then the drop-ins are the only
record of the cards they reach, so a failed run can be repeated in full. For the same
reason Mesh replaces its drop-in in one step, and stops when udev can't say which cards
a file is for. That includes a card that udev is still setting up: its record then has
no file, and the card would be missed.

A card can want a SecureOn password in the packet. Mesh sends none, so `mesh wake allow`
fails for a card that stays that way, and `mesh wake deny` turns that mode off too.

## Rejected

- Removing the old file when systemd says that the card keeps its name. A running
  card can't be asked as if it were booting. systemd compares `OriginalName=` with
  the name the card has now, not with the kernel's name at boot, so it can miss the
  file that would rename the card.
- Reading all files the way systemd does. The order, the merging of values and the
  rules for masks differ between systemd versions, and a mistake there tells people
  something false about a machine they can't reach.
- A systemd unit that sets the card with `ethtool` at boot. It needs a program that
  many machines lack, and it misses a card that is plugged in again.
- Finding the active `.link` file without udev. Mesh would have to repeat all of
  systemd's matching.

## Not covered

- A `.link` file added since the card last appeared can take over at the next
  restart. Mesh sees it when `mesh wake allow` runs after that.
- Other programs can change the card after boot. Mesh therefore never says that waking
  lasts. It only says when it ends or when it can't tell.
- A file saved in the instant between Mesh's move and its comparison is kept, but may
  need a second run.
- A command that is killed in the same instant can leave that file beside its place, as
  `.mesh-wake-…`.
