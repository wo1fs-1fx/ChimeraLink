# ChimeraLink troubleshooting

Step-by-step fixes for ChimeraLink on Macs and Linux computers. The Linux steps are written
for Ubuntu 26.04 with GNOME on Wayland, which ChimeraLink is made for and tested on. They
also cover a Linux computer that receives with nobody logged in, such as a home server or a
laptop with its lid closed. Start with the [quick checklist](#quick-checklist); the sections
after it go deeper. Windows notes are at the end and untested.

- [Quick checklist](#quick-checklist)
- [The other computer doesn't show up](#the-other-computer-doesnt-show-up)
  - [1. Same network, same subnet?](#1-same-network-same-subnet)
  - [2. Guest Wi-Fi, AP isolation, mesh systems](#2-guest-wi-fi-ap-isolation-mesh-systems)
  - [3. VPNs and firewall apps](#3-vpns-and-firewall-apps)
  - [4. Mac: Local Network permission](#4-mac-local-network-permission)
  - [5. Mac: firewall](#5-mac-firewall)
  - [6. Ubuntu: firewall](#6-ubuntu-firewall)
  - [7. Add the computer by address](#7-add-the-computer-by-address)
  - [8. Check from the command line](#8-check-from-the-command-line)
  - [9. Same ChimeraLink version on both computers?](#9-same-chimeralink-version-on-both-computers)
- [The device shows up, but sending fails](#the-device-shows-up-but-sending-fails)
  - [The verification codes don't match](#the-verification-codes-dont-match)
- [Messages and what they mean](#messages-and-what-they-mean)
- [Warnings at the top of the window](#warnings-at-the-top-of-the-window)
- [Received files](#received-files)
- [The background service on Linux](#the-background-service-on-linux)
- [The desktop companion on Linux](#the-desktop-companion-on-linux)
- [A Linux computer sleeps or drops off the network](#a-linux-computer-sleeps-or-drops-off-the-network)
- [Installing on Linux](#installing-on-linux)
- [Mac problems](#mac-problems)
- [Transfers are slow](#transfers-are-slow)
- ["Get ChimeraLink on another device" doesn't load](#get-chimeralink-on-another-device-doesnt-load)
- [Building problems](#building-problems)
- [A ChimeraLink window shows something that isn't ChimeraLink](#a-chimeralink-window-shows-something-that-isnt-chimeralink)
- [Logs and diagnostics](#logs-and-diagnostics)
- [Starting fresh](#starting-fresh)
- [Windows (untested)](#windows-untested)

## Quick checklist

1. ChimeraLink is **running on both computers**: on a Mac, its icon is in the menu bar; on
   Linux, `chimeralink status` says "ChimeraLink … is running" (see
   [the background service](#the-background-service-on-linux)).
2. Both are on the **same network**: same router, not a guest network, no VPN in the way.
3. Receiving isn't **Off** on the receiving computer (*Receive From → No One* in the menu bar
   or tray menu; on Linux: `chimeralink config get receive_mode`).
4. **Mac:** *System Settings → Privacy & Security → Local Network* → **ChimeraLink** is on.
5. **Linux:** if `ufw` is on, port **47474 TCP and UDP** is allowed.
6. **Both are awake:** a sleeping computer can't be found. A Linux laptop that should keep
   receiving unattended (idle or with its lid closed) must be on the charger, and closing
   the lid must not suspend it (see
   [A Linux computer sleeps](#a-linux-computer-sleeps-or-drops-off-the-network)).
7. Still invisible after ten seconds? **Add the other computer by address**: click
   **Add by address** next to *Nearby* and type its IP address or, on a Mac, a Linux
   computer's host name with `.local` (for example `linux-pc.local`).

ChimeraLink's *Settings → Diagnostics* shows which network interfaces it uses and how many
discovery messages it has sent and received; **Copy details** copies it all for a bug report.
Those details include your computer's local IP addresses and the path of ChimeraLink's
settings folder, which contains your user name: remove what you don't want to share before
you post them in a public issue.

## The other computer doesn't show up

ChimeraLink finds devices by sending small "here I am" messages every few seconds (UDP broadcast
and multicast, port 47474), and falls back to scanning your local network when it finds
nobody. Transfers use an encrypted connection on TCP port 47474. Anything that blocks those
messages or that port hides your devices from each other.

### 1. Same network, same subnet?

Find each computer's IP address:

| Computer | How |
|---|---|
| Mac | *System Settings → Wi-Fi → Details…* (next to your network) *→ TCP/IP*, or in Terminal: `ipconfig getifaddr en0` (try `en1` if that prints nothing) |
| Ubuntu | *Settings → Wi-Fi →* the gear next to your network, or in a terminal: `hostname -I` |

On a typical home network the first three numbers match, for example `203.0.113.23` and
`203.0.113.40`. If one computer has `203.0.113.x` and the other `198.51.100.x` (or
`10.0.0.x`), they're on **different networks**. That usually means:

- one of them is on a **guest network** (see below), or
- there are **two routers**, for example your provider's box plus your own Wi-Fi router or
  mesh system, each running its own network. Put the second one into *access point* /
  *bridge* mode, or connect both computers to the same one.

An address starting with `169.254.` means that computer didn't get an address from the router
at all: reconnect it to the network.

### 2. Guest Wi-Fi, AP isolation, mesh systems

- **Guest networks** are deliberately isolated: devices on them can't see anything else.
  Connect both computers to your main network.
- **AP isolation / client isolation** (called *Wireless Isolation*, *AP Isolated*, *Privacy
  Separator* and so on, depending on the router) stops Wi-Fi devices from talking to each
  other. Turn it off in the router's settings for your main network.
- **Mesh systems and some routers** drop broadcast/multicast traffic between nodes or between
  Wi-Fi and Ethernet. Transfers still work then, and ChimeraLink's backup scan of your network
  often finds the other computer anyway (it runs a few seconds after start while no devices
  are found, and when you click *Search again*). If it doesn't,
  [add the computer by address](#7-add-the-computer-by-address).
- 2.4 GHz and 5 GHz Wi-Fi from the *same* router are the same network; that's fine.

### 3. VPNs and firewall apps

- A **VPN** on either computer often sends all traffic, including traffic meant for your own
  network, into the tunnel. Disconnect it, or turn on the VPN app's option to allow local
  network access (named *Allow LAN*, *Local network sharing* or similar). Corporate VPNs often
  forbid local network access altogether.
- **Mac firewall apps** such as Little Snitch or LuLu: allow ChimeraLink and `chimeralink-core`
  incoming and outgoing connections on your local network.

### 4. Mac: Local Network permission

macOS asks before an app may talk to devices on your local network. Without this permission
ChimeraLink can't see or reach anything (errors such as "no route to host").

1. Open *System Settings → Privacy & Security → Local Network*.
2. Turn on **ChimeraLink**.
3. Quit ChimeraLink (menu bar icon → *Quit ChimeraLink*) and open it again.

If ChimeraLink isn't in the list, quit and reopen it: macOS asks the first time ChimeraLink looks for
devices. Because ChimeraLink isn't signed by Apple, macOS may ask again after you install a new
build; if devices disappear after an update, check this switch first (turning it off and on
again helps if it looks right but doesn't work).

**Using `chimeralink` in Terminal?** When the ChimeraLink app isn't running, `chimeralink send` and
`chimeralink devices` do the networking themselves, so macOS asks about Terminal (or iTerm …)
instead: allow it in the same list, or simply keep the ChimeraLink app running.

### 5. Mac: firewall

1. Open *System Settings → Network → Firewall*. If it's off, the firewall isn't the problem.
2. If it's on, click *Options…*:
   - **Block all incoming connections** must be **off**.
   - ChimeraLink (it may appear as `chimeralink-core`) must be set to **Allow incoming connections**.
     If it's missing, click **+** and add `/Applications/ChimeraLink.app`.

In Terminal:

```sh
/usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate   # is the firewall on?
/usr/libexec/ApplicationFirewall/socketfilterfw --getblockall      # must not be "enabled"
sudo /usr/libexec/ApplicationFirewall/socketfilterfw --add /Applications/ChimeraLink.app/Contents/MacOS/chimeralink-core
sudo /usr/libexec/ApplicationFirewall/socketfilterfw --unblockapp /Applications/ChimeraLink.app/Contents/MacOS/chimeralink-core
```

(Use `~/Applications/ChimeraLink.app/…` if that's where ChimeraLink is installed.)

### 6. Ubuntu: firewall

Ubuntu ships `ufw` installed but **inactive**, so on a fresh install the firewall isn't the
problem. If you've turned it on:

```sh
sudo ufw status                                        # "Status: inactive" = not the problem
sudo ufw allow 47474/tcp && sudo ufw allow 47474/udp
```

To allow only your local network, use for example
`sudo ufw allow from 203.0.113.0/24 to any port 47474 proto tcp` (and the same with
`proto udp`).

With **firewalld** instead:

```sh
sudo firewall-cmd --state
sudo firewall-cmd --permanent --add-port=47474/tcp --add-port=47474/udp && sudo firewall-cmd --reload
```

If you share installers from this computer (*Get ChimeraLink on another device*), also allow
`47476/tcp` for as long as sharing is on. And if another program holds port 47474, ChimeraLink
moves to another TCP port: `chimeralink status` shows the one in use on its `Ports:` line (it
reads `Ports:       peer 47474, UI 47475` when nothing moved); allow that one or free 47474.

### 7. Add the computer by address

When automatic discovery is blocked but the computers can still reach each other, add the
other computer by address. In the ChimeraLink window, click **Add by address** next to
*Nearby* and type the other computer's IP address (see [step 1](#1-same-network-same-subnet)).
On a Mac you can also type a Linux computer's host name followed by `.local`, for example
**`linux-pc.local`**: Ubuntu announces the name on the local network, and `hostname` on
that computer prints it. The help that appears after a few seconds without any device
found has the same field, and so does *Settings → Devices added by address*.
Add `:PORT` if it uses another port. ChimeraLink remembers the address and checks every 30
seconds whether that computer is online.

On the command line, `chimeralink send --to 203.0.113.23 --text hello` reaches the computer
with that IP address directly. From Linux, use the other computer's IP address, not its
`.local` name.

IP addresses can change when computers reconnect. The `.local` name doesn't; for IP
addresses, give the computer a fixed address in your router (often called a *DHCP
reservation*).

### 8. Check from the command line

Run these on the computer that should *send*. Put the other computer's IP address in place
of `203.0.113.23`; from a Mac, a Linux computer's `.local` name (such as `linux-pc.local`)
works too, but from Linux, use the IP address. On a Mac, the `chimeralink` command needs
one run of `install-macos.sh --cli` first.

| Test | Command |
|---|---|
| Can it see the other computer at all? | `ping -c 3 203.0.113.23` |
| Is the transfer port reachable? | `nc -vz 203.0.113.23 47474` |
| What does ChimeraLink discover? | `chimeralink devices --wait 5s` |
| Can ChimeraLink send directly? | `chimeralink send --to 203.0.113.23 --text hello` |

What the results mean:

| `devices` lists it | Direct `send --to` | Meaning and fix |
|---|---|---|
| yes | – | Discovery works. If the window still doesn't show it, quit and reopen ChimeraLink. |
| no | works | The computers can talk, but discovery messages (UDP) are blocked: router isolation or mesh, different subnets, NAT between the computers, or a firewall that allows TCP but not UDP. Allow UDP 47474 or [add by address](#7-add-the-computer-by-address). |
| no | fails | The receiver isn't reachable: check that ChimeraLink runs there, the address (from Linux, an IP address), its firewall ([Mac](#5-mac-firewall), [Ubuntu](#6-ubuntu-firewall)), a Mac's [Local Network permission](#4-mac-local-network-permission), a VPN, AP isolation, or a sleeping computer ([Linux](#a-linux-computer-sleeps-or-drops-off-the-network)). |

A computer with many network interfaces (for example more than 30 Docker networks or VM
bridges) lists at most 32 of its addresses in its discovery messages: the address it uses
to reach the internet first, then network cards (`en*`, `eth*`, `wl*`), with bridges and virtual
interfaces last. Devices on networks whose addresses don't fit can't see it through
discovery; add it by address there.

### 9. Same ChimeraLink version on both computers?

Discovery messages are signed with each computer's key, and ChimeraLink ignores the messages of
older versions. For a version from before signed discovery the log says
`ignoring unsigned announcements from <IP> ("<name>"): that device needs a newer ChimeraLink`;
for the first signed version it says `ignoring announcements in an older format from <IP>
("<name>"): that device needs a newer ChimeraLink`. In both cases the *Ignored packets* counter
in *Settings → Diagnostics* goes up. Update ChimeraLink on the other computer (on Linux, run
the new `chimeralink-linux-x64 install`; on a Mac, the new `install-macos.sh`). Until then,
*Search again* (the network scan) or [adding it by address](#7-add-the-computer-by-address)
still finds it.

The verification code also needs the same version on both sides. A receiver with the
current version waits 15 seconds for an older sender's half of the code and then declines
with "The other device didn't finish the verification."; a current sender shows no code
while an older receiver's request shows one. Update both computers.

Discovery messages also only count when they come straight from the computer that sent
them, because each message lists its sender's own addresses. If something rewrites
addresses on the way, ChimeraLink ignores the messages and the log says `ignoring announcements
for "<name>" from <IP>: that address isn't one the device announces as its own (relayed,
or a NAT in between)`. Examples are a virtual machine or container behind NAT, Docker port
publishing, or a router that connects two networks with NAT. Add the computer by address
instead.

## The device shows up, but sending fails

The sender sees the reason. The common ones:

| Message | What it means | What to do |
|---|---|---|
| Declined by *name* | The other person clicked Decline. | Ask them. |
| *name* is not receiving files right now | The receiver has receiving switched **Off**. | Switch it to *Everyone nearby* or *Trusted devices only* on the receiver (command line: `chimeralink config set receive_mode everyone`). |
| *name* only accepts from trusted devices | The receiver has **Trusted devices only**, and you aren't trusted there. | On the receiver, trust the sending computer (for example `chimeralink trust "MacBook Pro"`), or switch to *Everyone nearby* for a moment and tick *Always accept* when your request arrives. |
| Not enough disk space on *name* | The receiver needs the transfer's size plus 64 MB free. | Free up space on the receiver or choose another download folder there (`chimeralink config set download_dir …`). |
| No response from *name* | Nobody accepted within 3 minutes. On a Linux computer with nobody logged in, only `chimeralink accept` over SSH can answer. If the other computer never answers at all (not even when its 3 minutes are up), the sending computer gives up by itself 3½ minutes after its code appeared and takes the request back. | On the receiving computer, trust the sending one once (for example `chimeralink trust "MacBook Pro"`); then its transfers are accepted automatically. |
| *name* is busy - try again in a moment | The receiver already has too many unanswered requests from devices it doesn't trust (8 in total, or 2 from you), those waiting requests already list too many files (more than 64 MB of file list), or it is getting more requests than it reads at once. A request that its sender took back (cancelled, or the connection dropped) still counts until it would have timed out, 3 minutes after it appeared, and declining requests doesn't clear those places. Requests from trusted devices are counted separately and have their own capacity. | Answer or decline the waiting requests on the receiver, and try again (within 3 minutes the taken-back requests stop counting). If it keeps happening, something on the network may be flooding the receiver; trusting your own computers keeps them unaffected. |
| Couldn't set up the verification code with *name*. | Before the receiver asks its user, the two computers exchange what they need for the request's code. That didn't work: the connection dropped or stalled at that moment, it didn't finish within 15 seconds, or the receiver's answer didn't check out. Nothing was shown on the receiver, or the request was taken away again. | Send again. If it keeps happening with the same device, check that both run the same ChimeraLink version ([step 9](#9-same-chimeralink-version-on-both-computers)) and the network path (VPN, weak Wi-Fi). If it happens only with that one device and nothing explains it, something may be interfering: compare its fingerprint ([below](#the-verification-codes-dont-match)). |
| The other device didn't finish the verification. | Shown on a sending computer with an older ChimeraLink: the receiver waited 15 seconds for the sender's half of the verification code. | Update ChimeraLink on the sending computer ([step 9](#9-same-chimeralink-version-on-both-computers)). |
| Lost the connection to *name*. Try sending again. | The network path dropped while the receiver was deciding (Wi-Fi roaming, a docking station unplugged, the receiver went to sleep). ChimeraLink doesn't silently re-send the request elsewhere, so you never get two prompts: once a receiver has taken part in the verification code, the request stays with that address. | Send again. |
| “*file*” changed while sending | A file got smaller or changed while it was being sent. | Wait until the file is finished (a download, a recording, a training checkpoint) and send again. |
| The upload did not start in time | The receiver accepted, but the data didn't start within 2 minutes (the receiver shows "Sender never started"). | Usually the sender went to sleep or lost the network. Send again. |
| Transfer interrupted, or Interrupted | The connection broke during the transfer, or ChimeraLink was quit or the computer shut down. | Send again. Nothing half-finished was saved. |
| Security check failed: *name*'s identity has changed. | None of the device's addresses answered with the key ChimeraLink expected (for example, it was reset and has a new identity). ChimeraLink first tries every known address, so another computer on the same IP alone doesn't cause this. | Click *Search again*, remove and re-add a manually added address, and trust it again if needed. If nothing changed on that computer, compare its fingerprint ([below](#the-verification-codes-dont-match)): someone may be impersonating it. |

**Nothing appears on the receiver.** If its receiving is *Off* or *Trusted devices only*,
requests are declined without a prompt. On Linux, requests show up as notifications
only while someone is logged in; otherwise they're in the service log
([below](#requests-while-nobody-is-logged-in)).

**The receiver shows a request with a code, but the sending computer shows none.** The
sending computer shows the code once the request is on the receiver's screen: in the
device's row (`Waiting · 482 913`), at the top of *Devices* and under *Activity*;
`chimeralink send` adds it to its *Waiting for …* line. If it never appears there, the
receiver runs an older ChimeraLink: update it
([step 9](#9-same-chimeralink-version-on-both-computers)), and don't accept until you can
compare.

**The send went through without a code on either screen.** The other computer trusts
this one and accepted at once: then there's no request to answer and no code. That's
expected between your own trusted computers. If you haven't trusted that device
yourself, the code can't confirm that it's the computer you mean (something pretending
to be it can accept at once, too): compare its fingerprint
([below](#the-verification-codes-dont-match)), then trust it.

### The verification codes don't match

Decline the request (or cancel the send). Every request gets its own code, which the two
computers work out together; when they really talk to each other, both screens always show
the same code. A different code means the request didn't come from the computer you think,
or something sits between the two: for example another device on the network that copied
your computer's name. Matching codes by luck is one chance in a million, so don't accept a
request whose code you couldn't compare.

Then check the device itself:

- Compare the **fingerprint** (such as `48B3 DFFC 1A2B 3C4D 9E8F`): the device's menu in
  the sending computer's window shows the fingerprint of the device it sends to, and that
  device shows its own under *Settings → About* (`chimeralink status` prints it too). If
  they differ, the device in the list isn't the computer it's named after. Holding the
  pointer over *Device ID* in either place shows the full device ID.
- Look at the *Nearby* list for two devices with the same name. Send to your device by
  its ID (`chimeralink send --to 4F2A-9C1B …`), or trust it once you've compared its
  fingerprint: a trusted device's name and ID are then reserved for it.
- If you already trusted the wrong device, remove it under *Settings → Trusted devices*
  (or `chimeralink untrust <ID>`).

## Messages and what they mean

| Message | Where | What it means and what to do |
|---|---|---|
| This link has expired. Open ChimeraLink again. | A ChimeraLink window | Windows open with a one-time code that works once and for one minute (so the access token never appears on a command line). Open ChimeraLink again from the app menu, the tray icon or `chimeralink open`. A reload keeps working: the window remembers its access for as long as it's open. |
| ChimeraLink is open in another window. | An older ChimeraLink window | ChimeraLink keeps one window, and the newest one wins. Click **Use this window** to continue in this one, or just close it. A window that is still sending files stays open until they're sent. |
| This ChimeraLink belongs to another user of this computer. | A browser or script on Linux | You're connected as a different Linux user from the one ChimeraLink runs as; ChimeraLink only accepts its own user. Use that user's session (or `sudo -u` that user). |
| This folder is too big to send from the ChimeraLink window. | The window | Sending through the window has a size limit for the file list. Right-click the folder in Files → *Scripts* → **Send with ChimeraLink** (Finder: *Quick Actions*), or run `chimeralink send --to DEVICE PATH`. |
| Your trusted device "MacBook Pro" (4F2A-9C1B) isn't online. | `chimeralink send --to`, `chimeralink trust` | You asked for a trusted device by name or ID and it's asleep or away. If the message adds "Another device called … is online … but it isn't the trusted one", some other device uses the same name: only send to it with its ID (`--to 7C10-22AB`) if you know it's yours. |
| Note: "…" isn't a trusted device yet. If it asks to accept, check that both screens show the same verification code. | `chimeralink send --to` | You picked a device you haven't trusted by its name. If the other device asks its user, the *Waiting for …* line shows the request's code: compare it with the code on the receiver's screen before it's accepted. If the send goes through without a code, that device accepted at once (it trusts this computer, or pretends to), so no code could check it: compare its fingerprint, then trust it. |
| There's no desktop here to show ChimeraLink's window. | `chimeralink send PATH` over SSH | Without `--to` ChimeraLink would put the files in its window, which you can't see over SSH. Use `chimeralink send --to DEVICE PATH` (`chimeralink devices` lists them). |
| "Open ChimeraLink when I log in" stays off, as you chose. | `chimeralink install` | You turned it off in Settings (or used `--no-autostart`), updates keep that, and no login item is left. Turn it on in Settings or run `chimeralink install --autostart`. |
| couldn't remove ChimeraLink's login item, so it may still start when you log in | `chimeralink install` | Delete `~/.config/autostart/chimeralink.desktop` by hand and turn *Open ChimeraLink when I log in* off in Settings. |
| couldn't save "Open ChimeraLink when I log in" as off | `chimeralink install --no-autostart` | A ChimeraLink was still running, or config.json isn't writable. Turn the setting off in ChimeraLink's Settings. |
| Trusted "…" (…). Check that … shows the fingerprint … under Settings → About. | `chimeralink trust` | Compare the fingerprint with the one that device shows under *Settings → About* (or in `chimeralink status` on it). If it differs, run `chimeralink untrust <ID>` right away. |
| ChimeraLink isn’t answering right now. This window reconnects by itself. | A ChimeraLink window, which is dimmed and says *Reconnecting…* | ChimeraLink stopped or is restarting (quit, crash, update), and the window refuses actions until it is back. Wait a moment. If it stays that way, open ChimeraLink again from the app menu or the tray icon (on Linux: `systemctl --user start chimeralink`), and close the old window rather than reloading it. |
| This ChimeraLink only answers connections from this computer's own loopback address. | A browser or script | Something connected to ChimeraLink's window address from one of this computer's network addresses instead of 127.0.0.1 (a program bound to the LAN or docker0 address, or a port forward). Open ChimeraLink from the app menu, or use http://127.0.0.1:\<port>. |
| This ChimeraLink couldn't check who is connecting. | A ChimeraLink window or the `chimeralink` command on Linux | ChimeraLink couldn't tell which user account opened the connection, so it refused every request on it. Open ChimeraLink again from the app menu or the tray icon. If it keeps happening, look in chimeralink.log for "couldn't tell which user opened the connection". |
| Something else is answering on ChimeraLink's address. | A ChimeraLink window | The window lost its connection, and whatever answers on ChimeraLink's local address now can't prove it is your ChimeraLink, so the window stopped and never sent its key there. This happens when another program took ChimeraLink's port while ChimeraLink was restarting, or when ChimeraLink now uses a different settings folder. Close the window and open ChimeraLink again. If it keeps happening, check what listens on the port (`ss -ltnp 'sport = :47475'` on Linux, `lsof -nP -iTCP:47475 -sTCP:LISTEN` on a Mac), then restart ChimeraLink (on Linux: `systemctl --user restart chimeralink`). The window then shows this message on a page of its own, so reloading it can't load the other program's page. |
| Your file couldn't be accessed (ERR_FILE_NOT_FOUND) | A reloaded ChimeraLink window in a browser | The window had said ChimeraLink has quit, or that something else is answering on its address. Such a window never loads anything from ChimeraLink's address again. Close it and open ChimeraLink again from the app menu, the tray icon or `chimeralink open`. |
| `holds port N, so ChimeraLink uses it instead of port M` | The log | `chimeralink.socket`, which holds the background service's window port, still listens on port N, but ChimeraLink was given port M (`ui_port` in config.json, or `--ui-port` in the service's command line). Only `ui_port` moves the socket: set `"ui_port": M` in `~/.config/chimeralink/config.json` (and take any `--ui-port` out of the service), then run `chimeralink install`. See [Changing the window port](#changing-the-window-port). |
| `not using the socket that systemd passed` | The log | `chimeralink.socket` was edited to listen somewhere other than 127.0.0.1. Run `chimeralink install` to rewrite it. |
| Pick a name that doesn't look like a device ID. | Settings, first run, `chimeralink config set device_name` | Names like 6178-89A9 look like a device ID, which the device list and `--to` also use. Choose a name with other letters or spaces, for example "Home server". |
| `peer table full` / `too many new devices announced from <IP> within a minute (the address may be spoofed)` | The log | A device on your network is announcing many made-up devices, possibly pretending they come from another device's address. Trusted devices stay listed, and devices seen within the last hour come back with their next announcement; untrusted ones may drop off the list for a moment. A device that's new to this computer may not appear until the flood stops: add it by address, which isn't limited. |
| `transfer: offer … declined: the sender didn't finish the verification within 15s` / `… its verification nonce is malformed` | The receiver's log | A request ended before it was shown, because the sender's half of the verification code didn't arrive in time or wasn't valid. Now and then this is a dropped connection; the sender sees "Couldn't set up the verification code" or, with an older version, "The other device didn't finish the verification.". Many of them from a device you don't know mean something on the network is probing ChimeraLink. |
| `transfer: … no decision from … within 3m30s of showing the verification code; taking the offer back` | The sender's log | The other device showed the request (both screens had its code) but never answered, not even when its 3 minutes to decide were up, so the send ended with "No response from …" and the request was taken back. An honest ChimeraLink always answers in time; if this keeps happening with one device, compare its fingerprint ([above](#the-verification-codes-dont-match)). |

## Warnings at the top of the window

When something on this computer keeps ChimeraLink from working fully, *Devices* starts with
a warning: a title, the details (behind **Details** in a small window) and **Dismiss**.

| Warning | What to do |
|---|---|
| Incoming connections are blocked | The macOS firewall blocks all incoming connections. Turn off **Block all incoming connections**: [Mac firewall](#5-mac-firewall). |
| Automatic discovery isn’t working | This computer couldn't start discovery; the details say why. Devices can still be [added by address](#7-add-the-computer-by-address). Restart ChimeraLink once the cause is fixed. |
| Networking didn’t start | ChimeraLink couldn't start talking to other devices at all (shown in red). Read the reason in the details and in the log ([Logs](#logs-and-diagnostics)), then restart ChimeraLink. |
| This network is set to Public | Windows only: [set the network to Private](#windows-untested). |
| Check your network settings | Any other warning: the details say what to change. |

Dismiss hides a warning in that window; a new or different warning shows again.

## Received files

- **Files land only in your download folder**, and only once everything has arrived;
  while a transfer runs they sit in the hidden `.chimeralink-partial` folder inside it.
- **A program or script you received doesn't run ("Permission denied").** Received files
  keep their executable bit only when the sending device is trusted at the moment the
  transfer is accepted (accepted automatically, or with *Always accept* ticked). From
  any other device ChimeraLink saves them as plain files, so nothing someone else sends
  you can be started by accident. If you trust the file, make it executable:
  `chmod +x <file>`. To keep the bit for your own computers, trust them.
- **On a Mac, received apps and scripts are checked by Gatekeeper**, as described under
  [Mac problems](#mac-problems).

## The background service on Linux

`chimeralink install` sets up `~/.config/systemd/user/chimeralink.service`, which runs
`chimeralink serve --headless` as your user. With *linger* on, systemd starts it at boot and keeps
it running while nobody is logged in.

### Is it running?

```sh
chimeralink status                          # "ChimeraLink 1.0.0 is running (pid 1234)." and more
systemctl --user status chimeralink         # should say "active (running)"
journalctl --user -u chimeralink -n 50      # its last 50 log lines
loginctl show-user "$USER" -p Linger    # must say Linger=yes to run with nobody logged in
```

| What you see | Fix |
|---|---|
| `Linger=no` | `sudo loginctl enable-linger "$USER"`. Your user services then start at boot and keep running after you log out. |
| `inactive (dead)` | It was stopped, for example by `chimeralink quit` (systemd restarts it by itself only after a crash; the tray icon starts it again when you log in to the desktop or open ChimeraLink). Start it: `systemctl --user start chimeralink` (this starts `chimeralink.socket`, which holds its window port, too). If `systemctl --user is-enabled chimeralink` says `disabled`, also run `systemctl --user enable chimeralink`. |
| `failed` | Read the reason with `journalctl --user -u chimeralink -n 50`, fix it, then `systemctl --user restart chimeralink`. |
| `Unit chimeralink.service could not be found` | The service was never set up (installed with `--no-service`, or systemd wasn't reachable during the install). Run `chimeralink install` again from a normal desktop or SSH login. |
| `Failed to connect to bus` (or `… to user scope bus`) | You're in a `su` or `sudo -u` shell, which has no user session. Log in as yourself directly (desktop or SSH) and try again. |
| `another ChimeraLink core is running (pid N)` in the log | Something else runs ChimeraLink with the same settings, such as `chimeralink serve` in a terminal. Quit it (`chimeralink quit`), then `systemctl --user restart chimeralink`. |

### Changing how the service runs

Settings don't need the service file: `chimeralink config set …` changes them while it runs (see
`chimeralink config` for the list). Don't edit `chimeralink.service` itself: `chimeralink install`
rewrites it on every update. Other options of `chimeralink serve` (see `chimeralink serve -h`) go
into a drop-in that survives updates: run `systemctl --user edit chimeralink`, add a `[Service]`
section with an empty `ExecStart=` line followed by
`ExecStart=%h/.local/bin/chimeralink serve --headless` and your options, save, and run
`systemctl --user restart chimeralink`. The window port is the exception: see the next section.

### Changing the window port

The background service's window port (47475 unless you change it) belongs to `chimeralink.socket`,
which holds it while ChimeraLink restarts. So `--ui-port` in the service's command line doesn't
move it: ChimeraLink keeps the socket's port and logs `holds port 47475, so ChimeraLink uses it
instead of port …`. `chimeralink install` takes the socket's port from `ui_port` in
`~/.config/chimeralink/config.json`. To move it, for example to 47485:

```sh
chimeralink quit                          # stops the service and chimeralink.socket
nano ~/.config/chimeralink/config.json    # add the line  "ui_port": 47485,  right after the first {
chimeralink install                       # moves chimeralink.socket to 47485 and starts ChimeraLink again
```

`chimeralink status` then shows `Ports:       peer 47474, UI 47485`. To go back to 47475, delete
that line and run the same three commands.

### Opening the ChimeraLink window from another computer

The window is only served on the Linux computer's own `127.0.0.1`, but an SSH tunnel can
bring it to another computer, such as a Mac. ChimeraLink only accepts the window on the port
it actually uses, and the other computer's own ChimeraLink already has 47475 there, so first
give the Linux computer's ChimeraLink its own window port, 47485 (see
[Changing the window port](#changing-the-window-port)). Then, on the other computer:

```sh
ssh -N -L 47485:127.0.0.1:47485 you@linux-pc.local
```

Get the access token with `ssh you@linux-pc.local cat .config/chimeralink/ui-token`, and open
`http://127.0.0.1:47485/#token=<that token>` in a browser on that computer.

### Requests while nobody is logged in

Trusted devices are accepted automatically. Other requests appear in the service log:

```text
MacBook Pro wants to send you report.pdf (1.2 MB). Verification code: 482 913
  Accept:  chimeralink accept 3f2a9c1b
  Decline: chimeralink decline 3f2a9c1b
```

Follow it with `journalctl --user -u chimeralink -f` and answer within 3 minutes. The code
is new for every request; the sending computer shows the same one while it waits (in the
device's row, at the top of *Devices* and under *Activity*, or on the `chimeralink send`
line), so compare them before you accept. Received text
shows up as `Text from MacBook Pro (23 characters)`: the text itself is never written to the
log (so passwords you send yourself don't end up in the journal), and it isn't copied to a
clipboard while nobody is logged in. Read it under *Activity* in the ChimeraLink window.

## The desktop companion on Linux

When you log in, `chimeralink --background` starts from `~/.config/autostart/chimeralink.desktop` and
connects to the background service. It shows the tray icon and notifications, copies received
text to the clipboard, and opens the ChimeraLink window.

**No tray icon on GNOME.** GNOME shows tray icons only with an AppIndicator extension. Ubuntu
ships one (*Ubuntu AppIndicators*) and turns it on, but check:

```sh
gnome-extensions list --enabled | grep -i appindicator
```

If that prints nothing, turn it on with
`gnome-extensions enable ubuntu-appindicators@ubuntu.com` (package
`gnome-shell-extension-appindicator`), then log out and back in. Without a tray icon
everything else still works: open ChimeraLink from the app grid.

**The companion doesn't start at login.** Check that `~/.config/autostart/chimeralink.desktop`
exists. If it doesn't (installed with `--no-autostart`, or turned off in Settings), turn on
*Open ChimeraLink when I log in* in ChimeraLink's Settings, or run `chimeralink install --autostart`.
A plain `chimeralink install` (an update) keeps it off when you turned it off in Settings.
Opening ChimeraLink from the app grid starts it too. Settings always shows whether the login
item really exists; deleting the file by hand while the setting is on gets it re-created at
the next start, so use the Settings switch.

**If the log says `systemd-run --user --scope doesn't work here (…)`**, ChimeraLink starts the
programs it opens directly instead: they work, but close when the service restarts. Check
that `systemd-run --user --scope true` works in a terminal.

**Apps opened from ChimeraLink keep running when the service restarts.** When the background
service opens a file or link for you (**Open**, **Open link**) or owns the clipboard, it starts
that program in its own systemd scope, so an update, `systemctl --user restart chimeralink` or a
crash doesn't close it. `systemctl --user list-units 'run-*.scope'` lists them.

**The tray tooltip says "ChimeraLink — not connected".** The companion can't reach the background
service: see [Is it running?](#is-it-running). It reconnects by itself once the service is
back.

**Notifications have no Accept/Decline buttons.** Buttons need `notify-send` from libnotify
0.7.10 or newer (`notify-send --version`); Ubuntu 26.04's is new enough. If it's missing
(`sudo apt install libnotify-bin`) or too old, ChimeraLink shows plain notifications and opens its
window for requests instead (when *Show ChimeraLink when someone wants to send something* is on).
No notifications at all? Check that *Show notifications* is on in ChimeraLink's Settings and that
GNOME's *Do Not Disturb* is off (click the clock).

**The window opens as a Firefox tab.** ChimeraLink opens its own app window (no tabs or address
bar) with Google Chrome, Chromium, Microsoft Edge or Brave, and falls back to the default
browser when none is installed. Install Google Chrome (the `.deb` from google.com/chrome) or
Chromium (`sudo snap install chromium`). Everything works in the tab too.

**Received text isn't copied to the clipboard.** On Wayland this needs `wl-clipboard`
(`sudo apt install wl-clipboard`). Also check *Copy received text to the clipboard* in
Settings, and that you're logged in to the desktop with the companion running: with nobody
logged in there's no clipboard to fill.

**"Send Files…" in the tray just opens the window.** There's no file picker helper installed:
`sudo apt install zenity`. Or drag files onto a device in the window.

**No "Send with ChimeraLink" in Files.** Right-click the files → *Scripts* → **Send with
ChimeraLink** (the *Scripts* item appears only when there are scripts). Restart Files with
`nautilus -q`, and re-create the entry with `chimeralink integrate`.

**Opening ChimeraLink from a terminal over SSH only prints a status.** That's expected: without a
desktop session, plain `chimeralink` explains what's running and exits. Use `chimeralink status`,
`chimeralink send --to …` and friends over SSH.

**"Quit ChimeraLink" in the tray, but files still arrive.** By design: it quits only the
companion; the service keeps receiving. To stop receiving, set receiving to *Off*
(`chimeralink config set receive_mode off`), which lasts until you turn it on again. Stopping
the service lasts only a while: `chimeralink quit` stops it and `chimeralink.socket` until the
next boot, or until the tray icon finds it stopped and starts it again, which it does when you
log in to the desktop (with *Open ChimeraLink when I log in* on), when you open ChimeraLink and
when you click the tray's **Open ChimeraLink**.
`systemctl --user disable --now chimeralink.socket chimeralink.service` also keeps it from
starting at boot, but not from the tray icon. To remove the service and the login item for
good, run `chimeralink uninstall` (settings and received files are kept). (`systemctl --user
stop chimeralink` alone stops only the program; the next connection to its window port starts
it again.)

## A Linux computer sleeps or drops off the network

A sleeping computer is invisible to the others. ChimeraLink keeps it awake while a transfer
runs, but it can't stop a laptop's lid switch or the login screen from suspending it.

- **Keep a laptop plugged in.** On battery, Ubuntu suspends an idle or closed laptop to save
  power; the settings below are for when it's plugged in.
- **Closing the lid** suspends a laptop by default, even on the charger. To make it ignore
  the lid while it's on the charger, add a logind drop-in and reboot:
  ```sh
  sudo mkdir -p /etc/systemd/logind.conf.d
  printf '[Login]\nHandleLidSwitchExternalPower=ignore\nHandleLidSwitchDocked=ignore\n' |
    sudo tee /etc/systemd/logind.conf.d/lid.conf
  ```
- **Automatic suspend:** *Settings → Power → Power Saving Options → Automatic Suspend* →
  off for *When Plugged In*. The login screen has its own power settings and may suspend an
  idle machine nobody has logged in to. On an always-on machine the sure way is
  `sudo systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target`
  (undo with `unmask`).
- **Did it sleep?** `journalctl -b | grep -iE 'suspend|lid'` shows suspend and lid events since
  boot.
- **No Wi-Fi with nobody logged in.** The computer connects at boot only if the Wi-Fi
  connection and its password are available to all users. In *Settings → Wi-Fi →* the gear
  next to your network → *Details*, make sure *Connect automatically* and *Make available to
  other users* are on (re-enter the password if asked). To check:
  `nmcli connection show "<network name>" | grep -E 'connection.autoconnect:|connection.permissions:|psk-flags:'`
  should show `yes`, `--` (no user restriction) and `0 (none)` (password stored system-wide,
  not in your keyring).
- **Flaky discovery on Wi-Fi.** Wi-Fi power saving can delay broadcast and multicast packets.
  Turning it off often helps: in `/etc/NetworkManager/conf.d/default-wifi-powersave-on.conf`
  set `wifi.powersave = 2`, then `sudo systemctl restart NetworkManager`. A wired connection
  is even better.

## Installing on Linux

**"Permission denied" when running the program from a USB stick.** USB sticks are usually
mounted without permission to run programs. Copy the file into your home folder first, or use
`install-linux.sh`, which does that for you.

**"Exec format error" / "cannot execute binary file".** You copied the build for the other CPU
type. Use `chimeralink-linux-x64` on Intel/AMD and `chimeralink-linux-arm64` on 64-bit ARM;
`uname -m` tells you which one you have (`x86_64` or `aarch64`).

**`chimeralink: command not found`.** `~/.local/bin` isn't in your PATH yet. Ubuntu adds it when
you next log in (or open a new SSH session) now that the folder exists; for the current
terminal run `export PATH="$HOME/.local/bin:$PATH"`. The background service doesn't need
it.

**Don't use sudo.** ChimeraLink installs into your home folder and runs as you; `install-linux.sh`
refuses to run as root. Also install from your own login (desktop or SSH), not from a
`sudo -u` or `su` shell, so the service can be set up in your user session.

**The browser blocks the download from another computer.** The *Get ChimeraLink* page is plain
HTTP on your own network; choose *Keep* / *Allow download*, or copy the file with `scp` instead.

**`install-linux.sh` says the build "may not support --no-service".** The `chimeralink-linux-*`
file is older than the script. Use the files from the same `dist/` folder.

## Mac problems

**"ChimeraLink can't be opened" / "Apple could not verify…" / "is damaged".** ChimeraLink isn't
notarized by Apple. `install-macos.sh` clears the download quarantine for you; to do it by
hand: `xattr -dr com.apple.quarantine /Applications/ChimeraLink.app`. Or open *System Settings →
Privacy & Security*, scroll down and click **Open Anyway** next to the ChimeraLink message.

**`install-macos.sh` says "… came to this Mac through ChimeraLink from another device, so
this script won't install it".** The `ChimeraLink.app` it found (or the one you named with
`--app`) was received through ChimeraLink, or copied from one that was, and anyone who can
send files to this Mac could have sent it. Install from a `ChimeraLink-macOS.zip` that you
downloaded from the [Releases page](https://github.com/wo1fs-1fx/chimeraLink/releases) or
copied here yourself from the Mac that built it (next to the script, or with `--app`), or
build ChimeraLink. Zipping the received app doesn't help: a zip made from it with
Finder's *Compress* or `ditto` keeps ChimeraLink's marks, and the script refuses it with
"… holds a ChimeraLink.app that came to this Mac through ChimeraLink". If you sent that
copy yourself and trust it, the message shows the `xattr -dr …` commands that remove
ChimeraLink's marks: run them, then the script again.

**`install-macos.sh` says "… came to this Mac through ChimeraLink from another device, so
this script won't use it".** The `ChimeraLink-macOS.zip` it found (or named with `--app`),
or the `SHA256SUMS.txt` next to it, was received through ChimeraLink, or copied from one
that was. Anyone who can send files to this Mac could have sent it, together with a
matching `SHA256SUMS.txt`, so a received checksum can't vouch for a received zip. Copy
both files here yourself with AirDrop, a browser download or a USB drive. If you just
did, AirDrop may have saved your copies as `ChimeraLink-macOS 2.zip` and
`SHA256SUMS 2.txt` because older files were in the way: move them and the script into a
new folder (drag them in Finder or use `mv`; don't copy them), name them
`ChimeraLink-macOS.zip` and `SHA256SUMS.txt` there, and run the script there. If you
sent the file through ChimeraLink yourself and trust it, the message shows the
`xattr -d …` commands that remove ChimeraLink's marks: run them, then the script again.

**`install-macos.sh` says "… is a copy of a file that macOS had marked as downloaded" (or
"… of an app …").** The file was copied with `cp`, `ditto`, `unzip` or a similar tool from
one that came by AirDrop, a browser or ChimeraLink. Such a copy keeps the quarantine but
not the name of the app that downloaded it, so the script can't tell whether it came
through ChimeraLink. Move files instead of copying them (drag them in Finder or use
`mv`): moved files keep that name. Or delete the copy and AirDrop or download the file
again. If you made the copy yourself from files you trust, compare the SHA-256 that the
message shows with `SHA256SUMS.txt` on the Mac that built the zip, then run the
`xattr -d com.apple.quarantine '…'` command from the message (`xattr -dr` for an app) and
the script again.

**`install-macos.sh` says "… doesn't match its checksum in SHA256SUMS.txt next to it" or
"SHA256SUMS.txt next to … has no checksum for …".** The zip is damaged, or it and the
`SHA256SUMS.txt` beside it come from different builds. Copy both again from the same
`dist/` folder. (When Downloads already held an older copy, AirDrop renames the new one,
for example to `ChimeraLink-macOS 2.zip`: move the old files away and AirDrop again.)

**`install-macos.sh` says "couldn't find ChimeraLink-macOS.zip or ChimeraLink.app next to
this script".** Put the zip next to the script, run `./dist/install-macos.sh` from the
ChimeraLink folder after building, or name the app or zip with `--app`.

**No "Send with ChimeraLink" in Finder.** Right-click a file → *Quick Actions*. If it isn't
there:

1. In ChimeraLink, click *Settings → Right-click menu →* **Add to right-click menu** (it installs
   `~/Library/Services/Send with ChimeraLink.workflow`).
2. Make sure it's enabled: search System Settings for **Extensions** → *Finder*, or
   *Keyboard → Keyboard Shortcuts… → Services → Files and Folders* → tick
   **Send with ChimeraLink**.
3. Relaunch Finder: hold Option, right-click the Finder icon in the Dock → *Relaunch*.

**No notifications.** *System Settings → Notifications → ChimeraLink* → *Allow notifications* on;
the *Alerts* style keeps request notifications on screen until you answer. Check *Focus* (Do
Not Disturb) in Control Center. Requests always show in the ChimeraLink window too.

**Can't find the menu bar icon.** On MacBooks with a notch, menu bar icons can hide behind it
when there are many. Quit some menu bar apps, or open ChimeraLink again from Applications or
Spotlight to bring up its window.

**`chimeralink: command not found`.** Run `install-macos.sh` with `--cli`
(`bash ~/Downloads/install-macos.sh --cli` for a release, `./dist/install-macos.sh --cli`
after a build) and make sure `~/.local/bin` is in your PATH (the installer prints the line to
add to `~/.zprofile`).

**macOS asks before opening an app or script you received.** That's intended: like AirDrop,
ChimeraLink marks received files as downloaded, so Gatekeeper checks apps and scripts from other
computers. If you trust it, right-click → **Open**, or click **Open Anyway** in *System Settings
→ Privacy & Security*. To remove the mark from something you made yourself:
`xattr -dr com.apple.quarantine <item>`. ChimeraLink also gives received files an
attribute of its own, `engineering.chimera.link.received`, which only `install-macos.sh`
looks at (`xattr -dr engineering.chimera.link.received <item>` removes it). A script or program from a device you don't trust
also arrives without its executable bit ([Received files](#received-files)).

**The menu bar icon shows a number.** That many requests are waiting for your answer; open
ChimeraLink (or use the notification's buttons) to accept or decline them.

**ChimeraLink doesn't start on macOS 12.** ChimeraLink needs macOS 13 Ventura or later.

## Transfers are slow

- **Wi-Fi is almost always the limit.** Gigabit Ethernet tops out around 110 MB/s; Wi-Fi is
  usually well below that and varies a lot with distance and walls. Use the 5 GHz or 6 GHz
  network, or connect a computer by Ethernet. If *both* computers use Wi-Fi, every byte
  crosses the air twice; wiring one of them helps a lot.
- **Check the link speed.** Mac: hold Option and click the Wi-Fi icon (*Tx Rate*). Ubuntu:
  `nmcli device wifi list` (the `*` row shows the rate) or `iw dev`.
- **Many small files** are slower than one big file. For thousands of tiny files, pack them
  first (`tar czf`, or *Compress* in Finder/Files).
- **VPNs** that route local traffic through the tunnel make transfers slow (or impossible).
- **Closing a laptop's lid** on battery suspends it, even mid-transfer; for a Linux laptop,
  see [above](#a-linux-computer-sleeps-or-drops-off-the-network).

## "Get ChimeraLink on another device" doesn't load

- Type the address exactly as ChimeraLink shows it, including `http://` (not `https://`) and
  `:47476`. If ChimeraLink shows several addresses, try each one: the sharing computer might be
  on Wi-Fi and Ethernet at the same time.
- Check that sharing is still on: it turns itself off after 30 minutes.
- A build is missing from the page: ChimeraLink couldn't read it when sharing was turned
  on, and the log says `download page: leaving out <name>: <reason>`.
- Both computers must be on the same network ([step 1](#1-same-network-same-subnet)).
- On a Mac that shares: the [Local Network permission](#4-mac-local-network-permission) and,
  if the macOS firewall is on, allow ChimeraLink to accept incoming connections
  ([Mac firewall](#5-mac-firewall)). On a Linux computer that shares, with a firewall on:
  allow `47476/tcp` ([Ubuntu firewall](#6-ubuntu-firewall)).
- Firefox or Chrome warns that the download isn't secure: choose *Keep* / *Allow download*.
- To check a download, compare its SHA-256 with the one the share dialog shows on the
  computer that shares it (the page shows it too, but over the same plain HTTP as the
  file). In the folder you saved it to, run `sha256sum chimeralink-linux-x64` on Linux,
  `shasum -a 256 <file>` on a Mac, or `certutil -hashfile <file> SHA256` on Windows. A
  different value means the file is damaged or was changed on the way: don't run it.
- Still stuck? Get `chimeralink-linux-x64` another way: from the
  [Releases page](https://github.com/wo1fs-1fx/chimeraLink/releases), or with `scp` or a USB
  stick from a computer that has it, such as the `dist/` folder after a build (see
  [Get the program](../README.md#get-the-program)).

## Building problems

| Problem | Fix |
|---|---|
| `go: command not found` | Install Go 1.27.4 or newer from <https://go.dev/dl/> (or `brew install go`), then open a new Terminal window. |
| `go.mod requires go >= 1.27.4…` | Update Go (1.27.4 fixes security bugs in `net/http` and in the Go toolchain). With the default `GOTOOLCHAIN=auto`, Go downloads the right version by itself. |
| `xcode-select: error` / `swiftc not found` | `xcode-select --install`, or build only the Linux versions with `./scripts/build.sh --no-mac`. |
| `permission denied: ./scripts/build.sh` | Run `bash scripts/build.sh`. |
| `warning: rsrc failed …` | Only with `--with-windows`: the tool that adds the Windows icon couldn't be downloaded (offline?). The build continues; the Windows program just has the default icon. |
| Build fails in `go vet` / `go test` | Read the error above it; `--skip-tests` builds anyway. |
| `error: LICENSE is missing` (or `THIRD_PARTY_NOTICES.md`) | Both files ship with every build. Restore them from the repository (`git checkout -- LICENSE THIRD_PARTY_NOTICES.md`) or download the source again. |

`./scripts/build.sh --dry-run` prints every command without running anything.

## A ChimeraLink window shows something that isn't ChimeraLink

If a ChimeraLink window was ever reloaded while another program answered on ChimeraLink's address
(an older ChimeraLink version, or a window that said *Reconnecting…*), that program may have
installed a service worker for that address, and ChimeraLink windows then show something other
than ChimeraLink. Remove the site's data: in Chrome, *Settings → Privacy and security → Site
settings → View permissions and data stored across sites*, search `127.0.0.1` and delete
`127.0.0.1:47475` (or the window port shown by `chimeralink status`); in Firefox, *Settings →
Privacy & Security → Cookies and Site Data → Manage Data…* and remove `127.0.0.1`. Then open
ChimeraLink again. On Linux this can only happen while ChimeraLink is fully stopped: systemd's
`chimeralink.socket` keeps the port ChimeraLink's while the service restarts.

## Logs and diagnostics

**Log lines about limits.** `peer: too many connections from <address> (at most 32 at a time);
closing its oldest ones that no trusted device uses to make room` (`… 256 …` for an address a
trusted device used within the last 10 minutes; `… (at most 1024 at a time) …` for the total)
means a device opened more connections than ChimeraLink keeps open, so its oldest ones were
closed to make room. `… closing its new ones at once` means no connection could be closed
(every other one is a trusted device's, or is less than 2 seconds old and unused), so the new
one was turned away. `peer: too many offers are
arriving at once; told … that this device is busy` and `transfer: offer from device … answered
busy before it was read` mean requests were answered without being read. Each is logged at
most once per 30 s. Your trusted devices aren't held up by this. If the address isn't one of
your devices, something on the network is flooding ChimeraLink.

ChimeraLink writes a log file in its settings folder. It rotates at 5 MB (the previous one is
kept as `chimeralink.log.1`).

| Computer | Log files |
|---|---|
| Linux | `~/.config/chimeralink/chimeralink.log` (or `$XDG_CONFIG_HOME/chimeralink/`); the background service also logs to the journal: `journalctl --user -u chimeralink` |
| Mac | `~/Library/Application Support/ChimeraLink/chimeralink.log` (ChimeraLink's engine) and `~/Library/Logs/ChimeraLink/shell.log` (the menu bar app) |

If you set `CHIMERALINK_HOME`, the settings folder and the log are there instead.

Watching a log live:

```sh
journalctl --user -u chimeralink -f                                  # Linux service
tail -f ~/.config/chimeralink/chimeralink.log                            # Linux
tail -f ~/Library/Application\ Support/ChimeraLink/chimeralink.log      # Mac
```

**More detail.** On Linux, stop the service and run the core in the terminal:
`chimeralink quit`, then `chimeralink serve --headless --verbose`; press Ctrl+C when
done and `systemctl --user start chimeralink`. On a Mac, quit ChimeraLink and run
`/Applications/ChimeraLink.app/Contents/MacOS/chimeralink-core serve --verbose`.

**Diagnostics panel.** *Settings → Diagnostics* in the ChimeraLink window lists the network
interfaces ChimeraLink uses (with IP addresses), the discovery counters (messages sent and
received, devices found by scan) and any warnings. **Copy details** puts all of it on the
clipboard for a bug report.

**Before you post details or logs in a public issue,** read them through: the diagnostics
list your local IP addresses and the settings folder path (which contains your user name),
and the logs name devices, IP addresses and the files you sent or received. Replace
anything you'd rather keep private. Security problems don't belong in public issues at all:
see [SECURITY.md](../SECURITY.md).

## Starting fresh

Stop ChimeraLink first: on Linux, `chimeralink quit` and *Quit ChimeraLink* in the
tray; on a Mac, quit it from the menu bar. Then, in the settings folder (see
[Logs](#logs-and-diagnostics) for where it is):

- **Reset settings only:** delete `config.json`. That resets your settings, including the
  trusted devices list and addresses you added by hand. The device identity
  (`identity.pem`) and the transfer history stay, so other computers still recognise this
  one.
- **Reset everything:** delete the whole folder. This computer gets a **new identity** on the
  next start: a new device ID and fingerprint. Other computers see it as a new device and
  must trust it again; remove the old entry from their trusted devices.

Received files are never deleted by either step. Start ChimeraLink again afterwards (on
Linux: `systemctl --user start chimeralink`).

## Windows (untested)

Windows is no longer a target: the code still compiles, but it's untested and only built with
`./scripts/build.sh --with-windows`. If you try it anyway:

- **The network must be *Private*.** Windows hides your PC on *Public* networks: *Settings →
  Network & internet → Wi-Fi* (or *Ethernet*) *→* your network *→ Network profile type →*
  **Private network**.
- **Firewall:** when Windows Defender Firewall asks, allow ChimeraLink on **Private networks**.
  Missed it? ChimeraLink's *Settings → Diagnostics →* **Repair firewall** fixes the rules after a
  UAC prompt.
- **"Windows protected your PC" (SmartScreen):** ChimeraLink isn't code-signed; click
  **More info → Run anyway**.
- **Send to → ChimeraLink** is under *Show more options* on Windows 11.
- **Command line:** `ChimeraLink.exe` is a windowed program, so add `| Out-Host` in PowerShell:
  `& "$env:LOCALAPPDATA\Programs\ChimeraLink\ChimeraLink.exe" devices | Out-Host`.
- **Logs:** `%APPDATA%\ChimeraLink\chimeralink.log`.
