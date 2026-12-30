# Wake a machine

Use an awake machine on the PC's local network to wake its wired NIC. A Pi can
fill that role. A Mac at home can also send the packet; away from home it asks
an awake Mesh peer on the PC's LAN.

1. Enable Wake-on-LAN in the PC's firmware. Keep the NIC powered during sleep.
   Disable firmware ErP if it removes NIC standby power. Mesh does not change
   firmware settings.
2. Start the current Mesh daemon on the PC and at least one machine that stays
   awake on its LAN. Update the clients and senders too.
3. On the PC, run `mesh wake allow`. It also turns on waking in the network card,
   which needs root, so it may ask for your `sudo` password. If Mesh reports no wired network, check its
   default-route interface and gateway neighbor information. Linux needs `ip`;
   macOS uses `route`, `arp`, and `networksetup`.
4. While the PC is online, run `mesh add shaul@pc` from the Mac. If already
   adopted, run `mesh ls` to refresh its permission.
5. Suspend the PC, then run `mesh wake pc` from the Mac. The command reports the
   sender and succeeds when the PC's Mesh daemon responds. Allow up to 90 seconds.

To connect and wake in one operation, run `mesh pc`, `mesh pc -r`, or attach a
known session ID. Listing sessions never wakes a machine. If no sender is
available, leave another Mesh machine awake on the PC's LAN.
Automatic peer discovery uses the standard Mesh port 7337. The CLI also checks
adopted hosts at their configured ports.

To disable permission, run `mesh wake deny` on the PC. Reachable peers learn the
change in the background. A peer that misses the change may retain old permission
until reconnection or its 30-day expiry. Keep the PC online during a permission
change so peers can learn it.

After a gateway change, bring the PC online so Mesh can discover its new LAN.
After more than 30 days offline, bring it online to renew expired permission.
Do not delete the wake policy files to reset permissions.

A machine without mains or standby power
cannot receive a wake packet. Configure the firmware's AC power restoration
behavior separately if it should start after an outage.

## What Mesh changes on Linux

A network card forgets its wake setting at a restart. `mesh wake allow` keeps it
on through systemd. It finds the `.link` file that applies to the card and adds
one setting next to it, for example in
`/etc/systemd/network/99-default.link.d/90-mesh-wake.conf`:

```ini
[Link]
WakeOnLan=magic
```

All other settings stay in their own files, including those that name the card.
`mesh wake deny` removes this file again.

- This needs systemd 248 or newer. On an older one, or when no `.link` file
  applies to the card, Mesh writes nothing. Waking then lasts until the next
  restart, and the command says so.
- Mesh changes or removes this file only while it holds exactly what Mesh wrote. If
  you edit it, or put a link in its place, it stays as it is. The command fails if
  waking is then not set as you asked.
- A drop-in that systemd reads later can override the setting. Mesh then names
  that file and says that waking doesn't last.
- A `.link` file can apply to several cards. The setting then turns on waking for
  all of them from the next restart, and Mesh names the others. `mesh wake deny`
  turns it off for all of them.
- For interfaces that cannot wake a machine, such as bridges and tunnels, systemd
  logs `Could not set WakeOnLan to magic, ignoring`. This is harmless.

### The file of earlier versions

Earlier versions wrote `/etc/systemd/network/90-mesh-wake.link`. It replaces the
file that applied to the card before, and the card may have its present name, such
as `eth0`, only because of it. Mesh never changes or removes this file. While it is
there, it keeps waking on. `mesh wake deny` overrides it with a drop-in that says
`WakeOnLan=off`.

systemd before 248 doesn't read that drop-in. There `mesh wake deny` turns waking
off until the next restart and fails. Delete the line `WakeOnLan=magic` from the
file to keep it off.

To remove the file:

1. Make sure that you can reach the machine another way.
2. Check that no network setting depends on the card's present name. It can change.
3. Delete the file and restart.
4. Run `mesh wake allow` again.

## Sleep and sessions

The daemon prevents idle sleep while sessions are running, including detached
sessions. [Hibernated](hibernation.md) agent sessions have ended, so they no
longer hold the host awake. Linux needs working `systemd-inhibit` authorization; macOS uses
`caffeinate`. Unavailable inhibition logs once and leaves sessions usable. Forced
sleep, loss of power, and reboot can still interrupt sessions.

Mesh does not wake a sleeping machine from an HTTP request. Use `mesh wake`
before opening a private service on a sleeping host.
