# ChimeraLink

**AirDrop-style sharing between your Macs and Linux computers, over your own network.**

Drop a file on a device and it's there. ChimeraLink sends files, whole folders, text, links and
your clipboard between Macs and Linux computers (made for Ubuntu) on the same Wi-Fi or wired
network. Everything is encrypted end to end, nothing goes through the cloud, and there is no
account to create.

ChimeraLink is part of the Chimera family of apps, by the author of
[Chimera](https://chimera.engineering).

The Linux side also works unattended, for example on a laptop that spends its days closed,
on the charger, with nobody logged in: a background service receives files around the clock,
and when you do log in you get a tray icon, notifications with **Accept**/**Decline** buttons
and the ChimeraLink window. The examples in this guide use a Mac and a Linux laptop.

> Between Apple devices, AirDrop is still the best tool. ChimeraLink runs on computers (macOS and
> Linux), not on iPhone or iPad. Windows code exists but is untested; see
> [Other platforms](#other-platforms).

> **Unsigned builds.** There are no ready-made downloads: you build ChimeraLink yourself from
> this repository. The Mac app is only ad-hoc signed (no Apple Developer ID, not notarized),
> and the Linux and Windows programs aren't signed at all, so macOS and Windows treat them as
> software from an unidentified developer. See [Install on the Mac](#install-on-the-mac).

## Contents

- [What it is](#what-it-is)
- [How it works](#how-it-works)
- [Install on the Mac](#install-on-the-mac)
- [Install on the Linux laptop (Ubuntu 26.04)](#install-on-the-linux-laptop-ubuntu-2604)
- [Using ChimeraLink](#using-chimeralink)
- [Headless use over SSH](#headless-use-over-ssh)
- [Command-line reference](#command-line-reference)
- [Troubleshooting](#troubleshooting)
- [Security model](#security-model)
- [Ports](#ports)
- [Building and project layout](#building-and-project-layout)
- [Uninstalling](#uninstalling)
- [Other platforms](#other-platforms)
- [Reporting problems](#reporting-problems)
- [Third-party software](#third-party-software)
- [License](#license)

## What it is

- **Nearby devices appear on their own.** Open ChimeraLink on the Mac and the laptop shows up in
  its *Nearby* list within a couple of seconds, and the other way round. If your network gets
  in the way, add a computer by its IP address or host name (such as `linux-laptop.local`).
- **Send anything.** Files, whole folders (their structure is kept), text snippets, links and
  your clipboard. Drag onto a device, use Finder's *Quick Actions* on the Mac or the
  *Scripts* menu in Files on Ubuntu, or the command line.
- **Accept or decline, like AirDrop.** The receiver sees who is sending what, plus a 6-digit
  verification code that the sending computer shows too, made new for every request.
  Tick *Always accept from …* and that device's transfers come straight in from then on.
- **Nothing half-finished.** Files land in your Downloads folder (or one you pick) only once
  everything has arrived. A name that already exists becomes `name (1).ext`; nothing is
  overwritten.
- **Works with the lid closed.** On Linux, ChimeraLink runs as a systemd user service that keeps
  receiving while nobody is logged in. Over SSH you can check on it, send, accept and change
  settings with the `chimeralink` command.
- **Progress you can see.** A progress bar in the device's row and at the top of the
  window, speed and time left under *Activity*, cancel from either side, then *Show in
  Finder* (or *Files*) / *Open*.
- **Private by design.** Mutual TLS 1.3 between devices, keys that never leave the computer,
  no cloud, no account, no tracking.

What you need:

| Computer | Requirements |
|---|---|
| Mac | macOS 13 Ventura or later, Apple silicon or Intel. To build ChimeraLink: the Xcode Command Line Tools and Go 1.27.4 or newer. |
| Linux laptop | 64-bit Linux, x86-64 (or ARM64). Made for Ubuntu 26.04 LTS with GNOME on Wayland. Nice to have: systemd with `loginctl enable-linger` (receiving with nobody logged in), Ubuntu's AppIndicator extension (tray icon; on by default), Google Chrome or Chromium (the ChimeraLink window), `wl-clipboard` (clipboard), `notify-send` from `libnotify-bin` (notifications). |

All computers must be on the same local network: the same router, Wi-Fi or Ethernet.

## How it works

**Finding each other.** Every ChimeraLink says "here I am" every few seconds with a small UDP
message on port 47474 (broadcast, plus the multicast group `239.255.74.74`), and answers the
others right away, so devices appear within about two seconds. Some routers and mesh systems
drop that kind of traffic, so ChimeraLink also scans your local subnet for other ChimeraLink devices
when it can't find any (a few seconds after it starts, and when you click *Search again*).
And you can always add a computer by IP address or host name; ChimeraLink remembers it and checks
every 30 seconds whether it's online.

**Encryption.** On first start, each device creates its own key (ECDSA P-256) and a
self-signed certificate. Its **device ID** is the SHA-256 fingerprint of that public key.
Transfers use HTTPS with **mutual TLS 1.3** on TCP port 47474: both sides present their
certificates, the receiver knows exactly which device is sending, and the sender checks that
the receiver's key matches the device ID it picked, so nobody can quietly take its place.

**Trust.** The first time a new device sends you something, you get an *Accept* / *Decline*
prompt with a **verification code** such as `482 913`. The sending computer shows the same
code while it waits for your answer. The code is new for every request: the two computers
make it together from secret random numbers, in a way that neither of them can steer (see
[Security model](#security-model)). If both screens show the same code, you're talking to
the right computer. Tick **Always accept from …** to trust that device: from then on its
transfers are accepted automatically, like AirDrop between your own Apple devices. Trust is
tied to the device ID, not to a name or an IP address, so a stranger can't become trusted by
copying your Mac's name. To check a device without sending anything, compare its
**fingerprint** (such as `48B3 DFFC 1A2B 3C4D 9E8F`) in its menu with the one it shows
under *Settings → About*. A device that trusts you accepts what you send at once, so
neither screen shows a code: when you send to a device you haven't trusted yourself,
the code can't tell you it's the right one, so compare its fingerprint, then trust it.
A request nobody answers is declined after 3 minutes.

**All-or-nothing delivery.** The receiver writes incoming files into a hidden
`.chimeralink-partial` folder inside the download folder and moves them into place only when
every byte has arrived. A cancelled or failed transfer leaves nothing behind. The receiver
needs the transfer's size plus 64 MB of free space, or it declines with "Not enough disk
space on *name*".

## Install on the Mac

ChimeraLink isn't on the App Store and has no ready-made downloads, so you build it once from
a copy of this repository (`git clone` it, or use **Code → Download ZIP** on GitHub). It
takes a few minutes.

**About signing.** The build signs the app *ad hoc*: it has no Apple Developer ID signature and
isn't notarized, so Gatekeeper doesn't know it. `install-macos.sh` therefore removes the
download quarantine flag from the copy it installs; only use it with a build you made
yourself (or got from someone you trust). It checks a `ChimeraLink-macOS.zip` against
the `SHA256SUMS.txt` next to it, and it refuses a `ChimeraLink.app`, zip or
`SHA256SUMS.txt` that macOS marks as having arrived through ChimeraLink (anyone who can
send files to your Mac could have sent it), copies of one included, and a copy that no
longer says where it came from. It can only go by the marks macOS keeps on files, which
some tools drop, so also compare the SHA-256 it prints with `SHA256SUMS.txt` on the Mac
that built the zip. macOS may also ask again for the Local Network permission after you
install a new build. If you have an Apple Developer ID, `scripts/build-macos-app.sh` (the
step of `build.sh` that assembles the app) can sign with it instead: see `--sign` in its
`--help`. Notarizing is up to you.

1. **Install the tools** (one time). In Terminal:
   ```sh
   xcode-select --install        # Xcode Command Line Tools
   brew install go               # or download Go 1.27.4+ from https://go.dev/dl/
   ```
2. **Build** (in Terminal, inside the ChimeraLink folder):
   ```sh
   ./scripts/build.sh
   ```
   It runs the tests, then builds the Mac app and the two Linux versions into `dist/`. The
   first build may download the Go modules ChimeraLink uses, so be online. `--skip-tests` makes
   it quicker.
3. **Install:**
   ```sh
   ./dist/install-macos.sh
   ```
   This installs the `ChimeraLink-macOS.zip` next to it (after checking it against
   `dist/SHA256SUMS.txt`): it copies ChimeraLink into Applications (or `~/Applications` if
   you can't write to Applications), clears the download quarantine of the installed copy
   and opens it. Add `--cli` to also get the `chimeralink` command in Terminal (a link in
   `~/.local/bin`).
4. **Allow local network access.** When macOS asks whether ChimeraLink may find devices on your
   local network, click **Allow**. Missed it? *System Settings → Privacy & Security → Local
   Network* → turn on **ChimeraLink**. If the macOS firewall is on and asks about incoming
   connections, click **Allow** too.
5. **Welcome screen.** Name this Mac (that's how the laptop will see it), and choose whether
   ChimeraLink starts when you log in and whether to add **Send with ChimeraLink** to Finder.

ChimeraLink now lives in the menu bar; *Open ChimeraLink* there shows its window.

**The Finder Quick Action (optional).** If you skipped it on the welcome screen: ChimeraLink →
*Settings → Right-click menu →* **Add to right-click menu**. Then right-click files in
Finder → *Quick Actions* → **Send with ChimeraLink** and click the device to send to.

**Your other Macs.** Copy `dist/ChimeraLink-macOS.zip`, `dist/SHA256SUMS.txt` and
`dist/install-macos.sh` to the other Mac with AirDrop (or a USB drive), not through
ChimeraLink: the script won't use a zip or `SHA256SUMS.txt` that arrived through
ChimeraLink, because anyone who can send files to that Mac could have sent them, a zip
and a `SHA256SUMS.txt` that match each other included. AirDrop saves the files in
Downloads and renames a file whose name is already taken (`install-macos 2.sh`), and
ChimeraLink saves received files there too, so first move any older copies of these
three files out of Downloads on that Mac. Then run `bash ~/Downloads/install-macos.sh`
there. To use another folder instead, *move* the three files into it (drag them in
Finder, or use `mv`) and run `bash install-macos.sh` there; don't copy them with `cp`
or `ditto`: a copy no longer says where the file came from, so the script refuses it.
The script installs the zip next to it after checking it against `SHA256SUMS.txt`, and
prints the zip's SHA-256 (`Unpacking … (SHA-256 …)`). Compare that value with
`SHA256SUMS.txt` on the Mac that built it: the script's own checks can only go by the
marks macOS keeps on files.

**Updating.** Build again with `./scripts/build.sh` and run `./dist/install-macos.sh`. It
quits ChimeraLink, replaces it and opens the new version; settings, trusted devices and received
files are kept.

## Install on the Linux laptop (Ubuntu 26.04)

You need one file on the laptop: `chimeralink-linux-x64` (`chimeralink-linux-arm64` on an ARM
computer). Three ways to get it there:

**a) Download it from the Mac (easiest).**
1. On the Mac, open ChimeraLink → **Settings** → *Get ChimeraLink on another device* →
   **Share installers…** and switch on **Share installers on this network**.
2. ChimeraLink shows an address like `http://203.0.113.23:47476/`. On the laptop, open it in
   Firefox or Chrome and download **Linux (x86-64)**. (If the browser warns that the download
   isn't secure, keep it: the page is plain HTTP on your own network.)
3. Check the download: in the folder you saved it to, run `sha256sum chimeralink-linux-x64`
   and compare the result with the **SHA-256** that the Mac's share dialog shows for that
   build. The page shows the value too, with the command for each system, but it comes
   over the same network as the file: the value in the Mac's own window is the one to
   trust. The page also links ChimeraLink's license and the third-party notices.
4. Switch sharing off again; it also turns itself off after 30 minutes.

**b) Copy it with `scp`.** Once SSH works with keys (the laptop needs
`sudo apt install openssh-server`; then on the Mac, one time:
`ssh-copy-id you@linux-laptop.local`, with your user name and the laptop's host name):
```sh
scp dist/chimeralink-linux-x64 you@linux-laptop.local:
```

**c) USB stick.** Copy `chimeralink-linux-x64` from the Mac's `dist/` folder onto the stick,
then from the stick into your home folder on the laptop (programs can't run straight from
most USB sticks).

**Then install.** In a terminal on the laptop (or over SSH), in the folder with the file
(`cd ~/Downloads` after a browser download):

```sh
chmod +x chimeralink-linux-x64 && ./chimeralink-linux-x64 install
```

No sudo needed; everything goes into your home folder. It sets up:

- **The program** at `~/.local/bin/chimeralink`, so the `chimeralink` command works in new terminals
  (Ubuntu adds `~/.local/bin` to your PATH when you next log in).
- **A background service** (`~/.config/systemd/user/chimeralink.service`, running
  `chimeralink serve --headless`) that starts at boot and **receives files even when nobody is
  logged in**, as long as lingering is on for your user (the installer turns it on, or tells
  you to run `sudo loginctl enable-linger $USER`).
- **A tray companion** that starts when you log in to the desktop: the ChimeraLink icon in the
  top bar, notifications with **Accept**/**Decline** buttons, and received text copied to
  your clipboard. It talks to the background service; *Quit ChimeraLink* in the tray menu quits
  only the companion, the service keeps receiving.
- **ChimeraLink in the app grid.** It opens the ChimeraLink window as a Chrome app window (no tabs
  or address bar); without Chrome or Chromium it opens as a Firefox tab.
- **"Send with ChimeraLink" in Files**: right-click files or folders → *Scripts* →
  **Send with ChimeraLink**, then click the device.

It also tells you which optional helpers are missing (`wl-clipboard`, `libnotify-bin`,
Chrome or Chromium, `zenity`) and how to install them.

Options: `--no-service` skips the background service (ChimeraLink then receives only while you
are logged in and it runs), and `--no-autostart` doesn't start the tray companion at login
(it also removes a login item an earlier install left, and turns *Open ChimeraLink when I log
in* off). When you update, `install` keeps your choice: if you turned that setting off, it
stays off (it says so); `--autostart` turns it back on.

The laptop appears on the Mac under its computer name (for example *linux-laptop*). To change
that, click the pencil next to its name under *This device* at the top of the ChimeraLink
window (or use *Settings → This device*), or run
`chimeralink config set device_name "Linux laptop"`.

**Prefer a script?** `dist/install-linux.sh` does the same with a few extras: put it next to
the `chimeralink-linux-*` files (a USB stick is fine) and run `sh install-linux.sh`. It picks the
right build for the CPU, copies the program off a USB stick first if needed, runs
`chimeralink install` (with `--no-service` / `--no-autostart` if you give them), checks that the
service runs, and prints firewall and PATH hints.

**Firewall.** Ubuntu's firewall (`ufw`) is installed but off by default, so there's nothing to
do. If you've turned it on: `sudo ufw allow 47474/tcp && sudo ufw allow 47474/udp`.

**Updating.** Get the new `chimeralink-linux-x64` onto the laptop the same way and run
`./chimeralink-linux-x64 install` again. It replaces the installed copy and restarts the service;
settings, trusted devices and received files are kept. From the Mac in one go:
`scp dist/chimeralink-linux-x64 you@linux-laptop.local: && ssh you@linux-laptop.local ./chimeralink-linux-x64 install`.

## Using ChimeraLink

The ChimeraLink window has three views, switched at the top: **Devices** (what this
computer is doing, who can send to it, and the *Nearby* list of your other computers),
**Activity** (requests waiting for your answer, transfers running and finished; its button
counts the requests waiting and the transfers running) and **Settings**. Its look is dark
only, like the other Chimera apps, and so are the Mac app's menus and dialogs; it doesn't
follow the system's light mode. The round ChimeraLink mark at the top of *Devices* is a
switch: press it to stop receiving (transfers already running still finish), and again to
receive as before.

### Sending from the Mac

- **Drag** files or folders onto a device in the ChimeraLink window (or anywhere on the
  window, then click the device).
- **Choose files…** or **Choose folder…** at the top of *Devices*, then click the device.
- **Click a device** (or its **Send…** button) for its menu: *Send Files…*, *Send Folder…*,
  *Send Text…*, *Send Clipboard*, and *Trust this device*. It also shows the device's
  address, ID (hold the pointer over it for the full device ID), fingerprint and
  version.
- **Finder:** right-click → *Quick Actions* → **Send with ChimeraLink**, then click the device.
- **Dock:** drop files on ChimeraLink's Dock icon (it's in the Dock while the window is open),
  then click the device.
- **Menu bar** icon → **Send Files…**

### Sending from the Linux laptop

- **Tray icon** → **Send Files…** picks files (with `zenity` installed; otherwise it opens
  the window), then click the device in the ChimeraLink window.
- **Files (Nautilus):** right-click → *Scripts* → **Send with ChimeraLink**, then click the
  device.
- **The window** works exactly like on the Mac: drag files onto a device, or click it.
- **Command line:** `chimeralink send --to "MacBook Pro" ~/results.tar.gz` (see
  [Headless use over SSH](#headless-use-over-ssh)).

While the other computer decides, the device's row says *Waiting* with the request's
verification code (`Waiting · 482 913`); so do the top of *Devices* (with several sends
waiting, it points you to *Activity*) and the transfer's entry under *Activity*, and
`chimeralink send` prints it. Check that the other screen shows the same code. If nobody
answers there, the send ends after 3 minutes with "No response from …". A computer that
trusts you accepts at once, and then neither screen shows a code: that's expected
between your own trusted computers, but for a computer you haven't trusted yourself the
code can't confirm it's the right one, so check its fingerprint first
([Trusted devices](#trusted-devices)). While a transfer runs you see a progress bar in
the device's row and at the top of *Devices*, and the speed and time left under
*Activity*. Either side can cancel.

### Receiving

When someone sends you something, ChimeraLink shows who is sending, what (names and sizes) and
the **verification code** of this request, with **Accept** and **Decline**, plus a switch
**Always accept from …** that trusts the sender. Requests wait under *Activity* too.

- **On the Mac** the request appears in the ChimeraLink window and as a notification with
  Accept/Decline buttons. While requests wait, the menu bar icon shows how many (so does
  the Dock icon while the window is open).
- **On the laptop, logged in:** a notification with **Accept**/**Decline** buttons; click the
  notification itself to open the window (that's where *Always accept* is).
- **On the laptop, nobody logged in:** trusted devices are accepted automatically. Other
  requests wait (up to 3 minutes) for `chimeralink accept` over SSH; the service log shows the
  exact command (see [Headless use over SSH](#headless-use-over-ssh)).

In Settings you choose whether ChimeraLink comes to the front when a request arrives and whether
it shows notifications.

### Trusted devices

Trusting your own computers is what makes ChimeraLink feel like AirDrop: tick
**Always accept from …** once, or choose *Trust this device* in a device's menu (or run
`chimeralink trust "MacBook Pro"`), and their transfers arrive without a prompt. That also
means a trusted device can deliver files without asking you, so trust only computers you
control. Manage the list under **Settings → Trusted devices**; `chimeralink untrust`
removes one. Prefer to confirm even trusted devices? Turn off **Accept automatically from
trusted devices** in Settings.

Before you accept from a new device, and especially before you tick *Always accept*,
check that the sending computer shows **the same verification code** as the request (in
the device's row, at the top of *Devices* or under *Activity*; `chimeralink send` prints
it). Every request gets a new code. If they differ, decline: something is pretending to
be the other computer, or sits in between.

When you trust a device from its menu or with `chimeralink trust`, there's no request and
no code. Compare its **fingerprint** instead: the device's menu (and the command) shows
it, and the device itself shows the same one under **Settings → About**. (Holding the
pointer over *Device ID* in either place shows the full device ID.)

The code appears only when the receiving computer asks its user. A computer that trusts
the sender accepts at once, and then neither screen shows a code. So when you send to a
device you haven't trusted yourself, the code can't tell you whether it's the computer
you mean: compare its fingerprint first, then trust it.

### Text, links and the clipboard

Send a piece of text or a link with *Send Text…*, or whatever is on your clipboard with
*Send Clipboard* (command line: `--text "…"`, `--text -` for standard input, or
`--clipboard`). Up to 1 MB of text. The receiver shows it with **Copy** and, for links,
**Open link**, and copies it to the clipboard (setting *Copy received text to the
clipboard*, on by default). On the laptop that needs a desktop login and `wl-clipboard`;
with nobody logged in, the text waits under *Activity* in the ChimeraLink window. The text
itself never goes into a log or a notification: the service log only says
`Text from <device> (<N> characters)`, and notifications only say how long it is, so
passwords and codes you send yourself don't end up in the journal or in the list of
notifications.

### Where received files go

- Into your **Downloads** folder. Choose another one in **Settings → Save received files to**,
  or with `chimeralink config set download_dir ~/models`.
- Folders arrive with their structure intact; a name that already exists gets `(1)`, `(2)` …
- When it's done: **Show in Finder** (**Show in Files** on Linux) or **Open**.
- On the Mac, received files are marked as downloaded, like AirDrop does, so macOS checks an
  app or script from another computer before it opens it. ChimeraLink also gives them an
  attribute of its own, `engineering.chimera.link.received`, which stays on copies; only
  `install-macos.sh` looks at it.
- Programs and scripts keep their executable bit only when the sending device is trusted
  at the moment the transfer is accepted (also when you tick *Always accept* as you
  accept it). From any other device they arrive as plain files; if you trust one, make it
  executable yourself (`chmod +x <file>`).
- On the laptop, apps ChimeraLink opens for you (**Open**, **Open link**) keep running when the
  ChimeraLink service restarts or updates.

### Who can send to you

Choose at the top of *Devices* (**Everyone** / **Trusted only** / **Off**; the round mark
next to it switches receiving off and back on), in **Settings → Receiving**, under
**Receive From** in the menu bar/tray menu, or with `chimeralink config set receive_mode …`:

| Mode | `receive_mode` | What happens |
|---|---|---|
| **Everyone nearby** | `everyone` | Unknown devices need your OK; trusted devices are accepted automatically. (Default.) |
| **Trusted devices only** | `trusted` | Only trusted devices can send; everyone else is turned away without a prompt. |
| **Off** (*No One* in the menus) | `off` | Every transfer is declined. |

## Headless use over SSH

The laptop doesn't need a screen or a login: the background service does the receiving, and
the `chimeralink` command talks to it.

```sh
ssh you@linux-laptop.local

chimeralink status                         # running? device name, fingerprint, receive mode, download folder, transfers
chimeralink devices                        # who's nearby (--wait 5s looks longer, --json for scripts)

chimeralink send --to "MacBook Pro" ~/results/run-42.tar.gz    # progress, exit code 0 on success
chimeralink send --to "MacBook Pro" ~/datasets/eval            # a whole folder
chimeralink send --to "MacBook Pro" --text "training finished"

journalctl --user -u chimeralink -f        # watch requests arrive, with the exact accept command
chimeralink accept 3f2a                    # accept a waiting request (start of its ID is enough)
chimeralink accept 3f2a --trust            # ...and always accept from that device
chimeralink decline 3f2a
chimeralink trust "MacBook Pro"            # accept from the Mac without asking, from now on

chimeralink config                         # show all settings
chimeralink config get download_dir
chimeralink config set download_dir ~/models
chimeralink config set receive_mode trusted

systemctl --user status chimeralink        # the service itself
systemctl --user restart chimeralink
```

`--to` takes a device's name as `chimeralink devices` shows it (or the beginning of it, if that's
unique), the start of its device ID, or an IP address or host name (optionally with
`:port`). `chimeralink trust` needs the device to be online.

A trusted device's ID, its name and the name it uses now are reserved: `--to "MacBook Pro"`
or `--to 4F2A-9C1B` only ever sends to the device you trusted. If it's offline the command
fails and says so, even when another device calls itself that or has an ID that begins the
same way (it shows that device's ID in case you really mean it). An ID (4 or more hex
digits, like the short ID) always means the device with that ID, never one that is merely
called that. When `--to` picks a device you haven't trusted by its name, it prints a note:
if that device asks to accept, check that both screens show the same verification code
(a device that accepts at once shows none: compare its fingerprint instead). While the
other device decides, `chimeralink send` shows that
request's code: `Waiting for MacBook Pro to accept run-42.tar.gz... (verification code
482 913)`. `chimeralink trust` and `untrust` find devices the same way, and
`chimeralink trust` prints the device's fingerprint, to compare with what that device
shows under *Settings → About*.

Over SSH there's no desktop to show the ChimeraLink window on, so `chimeralink send PATH` without
`--to` tells you to use `chimeralink send --to DEVICE PATH` instead.

`chimeralink config` works whether or not ChimeraLink is running: with the service running it
changes the setting live, otherwise it edits the settings file. The keys are
`device_name`, `download_dir`, `receive_mode` (`everyone`, `trusted` or `off`),
`auto_accept_trusted`, `copy_text_to_clipboard`, `open_window_on_request` and
`notifications` (the last four `true` or `false`). `download_dir` is a folder path (a
relative path counts from the current folder; `~/models` works too) and is created if
needed.

A good setup for an always-on laptop: trust your Macs once with `chimeralink trust`, then either
leave receiving on *Everyone nearby* (strangers' requests simply time out when nobody answers)
or switch to `trusted`.

Note that `chimeralink quit` stops the background service too (and `chimeralink.socket`, the
systemd socket that holds ChimeraLink's window port while it restarts), but only for a while:
both start again with `systemctl --user start chimeralink`, at the next reboot, or when the
tray icon finds ChimeraLink stopped, which it does when you log in to the desktop (with *Open
ChimeraLink when I log in* on), open ChimeraLink or click the tray's **Open ChimeraLink**.
Disabling the units with `systemctl --user disable` doesn't stop the tray icon from starting
the service either. To stop receiving, set `receive_mode` to `off`; to remove the service and
the login item, run `chimeralink uninstall`. `systemctl --user stop chimeralink` alone stops
only the program: the next connection to its window port starts it again.

## Command-line reference

On the laptop the command is `chimeralink` (in `~/.local/bin`). On the Mac, run
`./dist/install-macos.sh --cli` once to get it; without that, use
`/Applications/ChimeraLink.app/Contents/MacOS/chimeralink-core`.

| Command | What it does |
|---|---|
| `chimeralink` | Open ChimeraLink, or bring its window to the front if it's running. On Linux this is the desktop companion (tray icon and window); without a desktop session it prints a short status instead. |
| `chimeralink --background` | The same, without opening the window (used at login). |
| `chimeralink send --to DEVICE PATH...` | Send files and folders now, with progress; exits 0 on success, 1 on failure. Uses the running ChimeraLink, or starts a temporary one. |
| `chimeralink send --to DEVICE --text TEXT` | Send text (`--text -` reads standard input); `--clipboard` sends the clipboard. |
| `chimeralink send PATH...` | Without `--to`: add the items to the ChimeraLink window and pick the device there (in a desktop session; over SSH it explains how to use `--to`). |
| `chimeralink devices [--wait 3s] [--json]` | List nearby devices. |
| `chimeralink accept ID [--trust]` | Accept a waiting transfer (the start of its ID is enough); `--trust` also trusts the sender. |
| `chimeralink decline ID` | Decline a waiting transfer. |
| `chimeralink trust DEVICE` / `untrust DEVICE` | Always accept from DEVICE (prints its fingerprint to compare) / ask again. |
| `chimeralink config` | Show all settings. |
| `chimeralink config get KEY` / `config set KEY VALUE` | Read or change one setting (keys in [Headless use over SSH](#headless-use-over-ssh)). |
| `chimeralink status` | Whether ChimeraLink runs, this device's fingerprint, and what it's doing. |
| `chimeralink open` | Show the ChimeraLink window. |
| `chimeralink quit` | Quit the running ChimeraLink (on Linux: the background service). |
| `chimeralink install [--no-service] [--no-autostart \| --autostart]` | Linux: install or update for this user (see [Install on the Linux laptop](#install-on-the-linux-laptop-ubuntu-2604)). Keeps a login-item opt-out unless you add `--autostart`; `--no-autostart` removes the login item. |
| `chimeralink uninstall` | Linux: stop ChimeraLink (tray companion and service) and remove what `install` set up. Settings and received files are kept. |
| `chimeralink integrate [--remove]` | Add or remove *Send with ChimeraLink* in the file manager (the Finder Quick Action on the Mac). |
| `chimeralink serve [options]` | Run the ChimeraLink core in the foreground: `--headless`, `--name NAME`, `--download-dir DIR`, `--receive everyone\|trusted\|off`, `--port N`, `--ui-port N`, `--verbose`. |
| `chimeralink open-url URL` | Handle a `chimeralink://open` or `chimeralink://reveal/ID` link (used by notifications). |
| `chimeralink version` | Print the version. |

Global option: `--config-dir DIR` (or the `CHIMERALINK_HOME` environment variable) keeps settings
in another folder. Every command takes `-h` for its options.

## Troubleshooting

The step-by-step guide is **[docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md)**. The usual
suspects:

- **The other computer doesn't show up:** both must be on the same network (not a guest Wi-Fi,
  no *AP isolation*, no VPN in the way). On the Mac, *System Settings → Privacy & Security →
  Local Network* → **ChimeraLink** must be on. On the laptop, if `ufw` is on, allow port 47474
  TCP and UDP. Still nothing? Add it by address: click **Add by address** next to
  *Nearby* and type its host name with `.local` (such as `linux-laptop.local`) or its IP.
  See
  [The other computer doesn't show up](docs/TROUBLESHOOTING.md#the-other-computer-doesnt-show-up).
- **The laptop doesn't receive while nobody is logged in:** check the service with
  `systemctl --user status chimeralink` and linger with `loginctl show-user $USER -p Linger`. See
  [The background service](docs/TROUBLESHOOTING.md#the-background-service-on-the-linux-laptop).
- **No tray icon, notifications without buttons, the window opens as a Firefox tab, the
  clipboard isn't filled:** see
  [The desktop companion](docs/TROUBLESHOOTING.md#the-desktop-companion-on-the-linux-laptop).
- **The laptop is unreachable after closing the lid:** it went to sleep; see
  [The laptop sleeps](docs/TROUBLESHOOTING.md#the-laptop-sleeps-or-drops-off-the-network).
- **A message you haven't seen before** ("This link has expired", "ChimeraLink is open in
  another window", "Lost the connection to …", "… is busy", "Couldn't set up the
  verification code with …", "Your trusted device … isn't online"): see
  [Messages](docs/TROUBLESHOOTING.md#messages-and-what-they-mean) and
  [sending fails](docs/TROUBLESHOOTING.md#the-device-shows-up-but-sending-fails).
- **The verification codes on the two screens differ:** decline; see
  [The verification codes don't match](docs/TROUBLESHOOTING.md#the-verification-codes-dont-match).

Logs: on Linux `~/.config/chimeralink/chimeralink.log` and `journalctl --user -u chimeralink`; on the Mac
`~/Library/Application Support/ChimeraLink/chimeralink.log` and `~/Library/Logs/ChimeraLink/shell.log`.
*Settings → Diagnostics* shows network interfaces and discovery counters, and
**Copy details** copies them for a bug report (read
[Reporting problems](#reporting-problems) before you post them).

## Security model

- **Every computer has its own identity:** an ECDSA P-256 key and a self-signed certificate,
  created on first run and kept only on that computer (`identity.pem`, readable only by you).
  The **device ID** is the SHA-256 fingerprint of the public key.
- **Every transfer is encrypted with mutual TLS 1.3.** Both sides prove who they are, and the
  sender checks that the receiver's key matches the device ID it chose.
- **Every request has its own verification code.** When ChimeraLink asks you about a
  request, the two computers first agree on a 6-digit code: the receiving computer commits
  to a secret random number before it sees the sender's, the sender then reveals its own,
  and the code is made from both numbers and both device IDs. So neither computer can
  choose the code, and the sending computer learns it only once your request is on screen.
  The request shows it on the receiving computer; on the sending computer it's in the
  device's row, at the top of *Devices* and under *Activity* (`chimeralink send` prints
  it).
  - *What it protects against:* a device on your network that pretends to be one of your
    computers (by copying its name) or sits between two of them and passes everything on.
    Encryption keeps others from reading or changing a transfer between two computers
    that know each other's keys; at first contact, before you trust a device, the code is
    how you check that the other end really is the computer you mean.
  - *How well:* if both screens show the same code, you're talking to the right computer.
    Something in the middle makes the codes match only by luck: one chance in a million
    for each attempt, and every attempt puts a request on your screen that you can
    decline (or makes a send fail on the sending computer). Devices you haven't trusted
    can have at most 8 requests showing, and one that its sender takes back keeps its
    place until it would have timed out (3 minutes after it appeared), so they can't make
    attempts quickly. The sending computer keeps a code on screen only while the other
    computer could still answer: 30 seconds after that computer's 3 minutes to decide
    are up, it stops waiting and takes the request back.
  - *When there's no code:* transfers that the receiving computer accepts at once
    because it trusts the sender. Their trust is tied to the device's key, which never
    leaves that computer. The sending computer shows no code then either, so sending to
    a computer you haven't trusted yourself can't be checked by the code (it may accept
    at once): compare its fingerprint, then trust it.
- **Fingerprints for checks outside a transfer.** Each device has a fingerprint: the
  first 20 characters of its device ID (80 bits), such as `48B3 DFFC 1A2B 3C4D 9E8F`.
  Making another key with the same fingerprint is out of reach of key grinding. A
  device's menu shows its fingerprint (and its full device ID in the tooltip of *Device
  ID*), *Settings → About* shows this computer's own, `chimeralink trust` prints the
  trusted device's and `chimeralink status` this computer's. When you trust a device
  without a request (*Trust this device*, `chimeralink trust`), compare the fingerprint
  on both computers.
- **Trusted devices** are remembered by device ID, not by name or IP address, and
  `chimeralink send --to` reserves a trusted device's ID and name for that device, including
  its new name after it renames itself. Device names can't look like a device ID (such as
  6178-89A9). A trusted device can deliver files without asking you (unless you turn off
  *Accept automatically from trusted devices*), so trust only computers you control.
- **Discovery is signed.** Every "here I am", answer and "goodbye" message is signed with
  the device's key and lists the device's own addresses. So another computer on your
  network can't change how your devices appear (name, whether they receive, where they
  are) or make them disappear, can't stand in for a device by passing on its messages,
  and can't bring back a device that left by replaying old messages. A flood of made-up
  devices can't push your trusted devices out of the list. Another computer can still
  give its own device any name, so look for the *Trusted* label, or compare the
  fingerprint or the request's verification code; names that look like a device ID are
  shown as "Device …".
- **A noisy or hostile device can't wear ChimeraLink down:** each address may keep only a
  limited number of connections open at once. When that limit (or the total) is reached,
  the oldest connections your trusted devices aren't using make room for new ones, so
  your trusted devices still get through. Requests from devices you haven't trusted have
  their own limited capacity, size and history budget, requests ChimeraLink would turn down
  anyway are answered without being read, and a request listing more than 200,000 files
  is turned down as soon as that shows. So a flood of connections or offers doesn't hold
  up your trusted devices or push out your history.
- **You choose who may send** (everyone with your OK, trusted only, or no one), and every
  incoming item is checked: received files are only ever written inside your download folder,
  unsafe file names are cleaned up, and sizes are limited. Programs and scripts from a
  device that isn't trusted when you accept arrive without their executable bit, so they
  can't run until you make them executable yourself.
- **ChimeraLink can only be controlled from the computer it runs on, by you.** The window and the
  `chimeralink` command talk to it over `127.0.0.1`, which other computers can't reach, and every
  request needs a secret token (in `ui-token` in the settings folder, readable only by you), so
  web pages you visit can't control it either. The token is never put on a command line:
  windows open with a one-time code that expires after a minute. ChimeraLink only answers
  connections from this computer's own loopback address, and on Linux it also refuses
  connections from every other user account on the computer (for example a service
  account an AI tool runs under), even if one got hold of the token. After a restart,
  the `chimeralink` command, the tray icon and an open window first check that what answers
  really is your ChimeraLink before they send it anything, so a program another account
  started on ChimeraLink's old address gets nothing. On the laptop, systemd holds ChimeraLink's
  window port even while ChimeraLink restarts or updates, so no other program can take it.
  A window that says ChimeraLink has quit, or that something else is answering on its
  address, turns into a page of its own that never contacts that address again
  (reloading it only shows the browser's "file couldn't be accessed" page): close it and
  open ChimeraLink again. (If a window keeps saying *Reconnecting…*, close it and open
  ChimeraLink again rather than reloading it.)
- **Notifications don't show received text.** A text notification only says how long the
  text is ("28 characters – copied to the clipboard"), on the Mac and on Linux alike:
  received text is often a password, macOS keeps notifications in Notification Center,
  and on Linux every account on the computer can read a notification's text while it is
  shown.
- **Received apps and scripts are checked on the Mac:** ChimeraLink marks what it receives as
  downloaded, so Gatekeeper asks before an app or script from another computer runs.
- **No internet, no cloud, no account, no tracking.** Devices talk to each other directly on
  your local network.
- **Good to know:** to be discoverable, ChimeraLink announces its device name, platform, version,
  receive mode and IPv4 addresses on your local network (unencrypted), so pick a name you're happy for others
  on the network to see. The *Get ChimeraLink on another device* page is plain HTTP, serves
  nothing but the ChimeraLink builds, their license files and the page's font, and only
  while you have it switched on;
  compare a download's SHA-256 with the one in the share dialog of the computer that shares
  it. The apps aren't signed by Apple; `SHA256SUMS.txt` in `dist/` lets you check that a
  copy is exactly what you built.
- **Found a security problem?** Please report it privately, not in a public issue:
  [SECURITY.md](SECURITY.md) explains how, and lists the known limitations.

## Ports

| Port | Protocol | What for | Who connects |
|---|---|---|---|
| 47474 | TCP | Transfers between devices (HTTPS, mutual TLS 1.3) | Other ChimeraLink devices on your network |
| 47474 | UDP | Finding devices (broadcast and multicast group `239.255.74.74`) | Other ChimeraLink devices on your network |
| 47475 | TCP | The ChimeraLink window and the `chimeralink` command (local API), bound to `127.0.0.1` | Only this computer |
| 47476 | TCP | *Get ChimeraLink on another device* download page (plain HTTP), only while sharing is on | Your other computers, temporarily |

If another program already uses TCP port 47474, ChimeraLink picks a free port and announces it to
the other devices (port 47475 falls back the same way). A firewall rule for port 47474 then
doesn't cover it; `chimeralink status` shows the ports in use.

## Building and project layout

You need Go 1.27.4 or newer (go.mod asks for it; earlier 1.27 releases have security bugs in
`net/http` and in the Go toolchain), and for the Mac app the Xcode Command Line Tools
(`xcode-select --install`).

```sh
./scripts/build.sh                 # Mac app + Linux x86-64 and ARM64 (on a Mac)
./scripts/build.sh --no-mac        # only the Linux builds (works on Linux too)
./scripts/build.sh --skip-tests    # skip "go vet" and "go test"
./scripts/build.sh --version 1.2.0 --out ~/Desktop/chimeralink-release
./scripts/build.sh --with-windows  # also the (untested) Windows build
./scripts/build.sh --dry-run       # print the commands without running them
```

What lands in `dist/`:

| File | What it is |
|---|---|
| `ChimeraLink.app`, `ChimeraLink-macOS.zip` | The Mac app for Apple silicon and Intel, plain and zipped. It carries both Linux builds for *Get ChimeraLink on another device*, and the license files. |
| `chimeralink-linux-x64`, `chimeralink-linux-arm64` | Linux, x86-64 and ARM64 |
| `install-macos.sh`, `install-linux.sh` | Installers |
| `LICENSE`, `THIRD_PARTY_NOTICES.md` | ChimeraLink's license (MIT) and the licenses of the third-party software in the builds |
| `SHA256SUMS.txt` | Checksums of the files above; check with `shasum -a 256 -c SHA256SUMS.txt` (Linux: `sha256sum -c SHA256SUMS.txt`), adding `--ignore-missing` where you copied only some of the files |
| `ChimeraLink-Windows-x64.exe` | Only with `--with-windows` (then also inside the Mac app) |

The version comes from the `VERSION` file.

Developer shortcuts (`make help` lists them):

| Command | What it does |
|---|---|
| `make` / `make build` | `scripts/build.sh` (pass options with `BUILD_FLAGS="--skip-tests"`) |
| `make linux` | Only the Linux builds (`--no-mac`) |
| `make windows` | Everything plus the untested Windows build (`--with-windows`) |
| `make quick` | Build the core for this computer only, into `build/chimeralink` |
| `make test` | `go test -race ./...` |
| `make test-ui` / `make test-ui-e2e` | Web UI unit tests (Node), and end-to-end tests in headless Chrome against a fake core. The window also runs on its own demo data: add `#demo` to its address (`#demo-linux`, `#demo-empty` and `#demo-firstrun` show other states). |
| `make test-mac` | Unit tests of the Mac menu bar app (nothing is shown on screen) |
| `make vet` | `go vet` for every OS and CPU that must compile (macOS, Linux, Windows) |
| `make run` | Run the core in the foreground with verbose logging |
| `make icons` | Regenerate the icons (Mac) |
| `make clean` | Delete `build/`, `dist/` and generated files |

One Go program, the "core", runs on every operating system and serves the interface (a small
web app) on `127.0.0.1`. On the Mac a small Swift app hosts it in the menu bar. On Linux the
core runs as the background service, and the desktop companion (the same program, run as
`chimeralink`) provides the tray icon, notifications and the Chrome app window. The architecture
and every contract between the parts are in [docs/SPEC.md](docs/SPEC.md).

| Path | Contents |
|---|---|
| `cmd/chimeralink/` | The `chimeralink` program and command-line interface |
| `internal/app/` | Wiring, the local API for the interface, the download page |
| `internal/config/` | Settings |
| `internal/discovery/` | Finding devices: UDP announcements, subnet scan, add by address |
| `internal/peer/` | Device-to-device HTTPS API with mutual TLS |
| `internal/transfer/` | Sending and receiving |
| `internal/identity/` | Device key, certificate and fingerprint |
| `internal/fsutil/` | Safe file names, folder walking, free space |
| `internal/platform/` | Operating-system integration (notifications, clipboard, right-click menus, install, the systemd service) |
| `internal/tray/` | Tray icon on Linux (and Windows) |
| `internal/protocol/` | Wire format shared by all devices |
| `web/` | The interface (HTML, CSS, JavaScript, embedded into the program) |
| `macos/` | The Swift menu bar app |
| `scripts/` | Build, install and icon scripts, and Go tests for them |
| `assets/icons/` | Generated icons |
| `docs/` | [Specification](docs/SPEC.md) and [troubleshooting guide](docs/TROUBLESHOOTING.md) |
| `LICENSE` | [The MIT License](LICENSE) |
| `SECURITY.md` | [How to report a vulnerability](SECURITY.md), and the known limitations |
| `THIRD_PARTY_NOTICES.md` | [Third-party components and their licenses](THIRD_PARTY_NOTICES.md) |
| `TRADEMARKS.md` | [The names and branding](TRADEMARKS.md), which the MIT License doesn't cover |
| `.github/` | The bug report form for GitHub issues |

## Uninstalling

Files you received are never touched.

**Linux laptop**
1. Run `chimeralink uninstall`. It stops the tray companion and the background service and
   removes the program, the service, the app-grid entry, the login item and the Files
   script. (`sh install-linux.sh --uninstall` does the same and also cleans up a service
   left by older versions.)
2. To remove your settings, device identity and history too: `rm -rf ~/.config/chimeralink`.

**Mac**
1. Quit ChimeraLink from its menu bar icon.
2. Delete `ChimeraLink.app` from Applications (or `~/Applications`).
3. To remove everything else too, delete:
   - `~/Library/Application Support/ChimeraLink` (settings, identity, history)
   - `~/Library/Services/Send with ChimeraLink.workflow` (the Finder Quick Action)
   - `~/Library/Logs/ChimeraLink`
   - `~/.local/bin/chimeralink`, if you used `--cli`
4. If ChimeraLink started when you logged in (*Start ChimeraLink when I log in* on the
   welcome screen, *Open ChimeraLink when I log in* in Settings, or *Open at Login* in the
   menu bar), check *System Settings → General → Login Items*.

## Other platforms

The Windows code is still in the repository and still compiles, but it's **untested** and no
longer built by default. To build it anyway: `./scripts/build.sh --with-windows` (or
`make windows`). That produces `dist/ChimeraLink-Windows-x64.exe` and adds it to the Mac app's
*Get ChimeraLink on another device* page; on the PC, run it and follow its setup. The old
Windows notes are in
[docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md#windows-untested).

## Reporting problems

**Security problems:** don't open a public issue. Report them privately as described in
[SECURITY.md](SECURITY.md) (the repository's **Security** tab → **Report a vulnerability**).

**Bugs:** open an issue with the ChimeraLink version (`chimeralink version`), the operating
systems involved, what you did and what happened. Diagnostics and log lines help, but read
them through first: the diagnostics list your local IP addresses and the path of the settings
folder (which contains your user name), and the logs name devices, IP addresses and the files
you sent or received. Replace anything you don't want to publish.

## Third-party software

ChimeraLink is built with a few Go modules (`fyne.io/systray`, `github.com/godbus/dbus/v5`,
`golang.org/x/net`, `golang.org/x/sys`, `golang.org/x/text`) and the Go standard library, and
its interface uses the Archivo font. They keep their own licenses (Apache 2.0, BSD and the SIL
Open Font License); see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). `scripts/build.sh`
puts that file and [LICENSE](LICENSE) next to the programs in `dist/` and inside the Mac
app, and the *Get ChimeraLink on another device* page links both when they sit next to the
builds it shares (as they do in the Mac app).

## License

ChimeraLink is released under the [MIT License](LICENSE); the copyright line is in that
file.

The MIT License covers ChimeraLink's code and documentation. It grants no rights to the
Chimera and ChimeraLink names, the ChimeraLink mark, the icons or other branding, and a
fork uses its own name and icon: see [TRADEMARKS.md](TRADEMARKS.md). The Archivo font
keeps its own license, the SIL Open Font License 1.1, and the other third-party
components keep theirs ([THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)).
