<div align="center">

<img src="docs/icon.svg" width="96" alt="">


# Fresta

[![Latest version](https://img.shields.io/github/v/release/morkin1792/fresta?label=version)](../../releases/latest) [![Build](https://github.com/morkin1792/fresta/actions/workflows/build.yml/badge.svg?branch=main)](../../actions/workflows/build.yml)

**Normal internet on networks that only let WhatsApp through, or only DNS**


📱 some mobile plans · ✈️ planes · 🏨 hotels · 🏢 offices · 📶 public Wi-Fi

[⬇️ Download](../../releases/latest) · [🖥️ Set up the server](#1-set-up-the-server) · [📱 Connect your phone](#2-connect-your-phone) · [🛠️ Something is not working](#something-is-not-working)

<img src="docs/how-it-works.svg" width="820" alt="Your phone or computer reaches your server by HTTPS, WhatsApp or DNS, whichever gets through the network that blocks you, and the server reaches the internet">

</div>

You run a small server on a machine with good internet. Your phone or computer
reaches it by whichever way works where you are. Once connected, your apps and
browser work as usual.

<div align="center">

<img src="docs/start.png" width="250" alt="The app asks how to connect: with WhatsApp or with an access code"> <img src="docs/connected.png" width="250" alt="The app, connected through HTTPS"> <img src="docs/share.png" width="250" alt="The app shows a QR code that lets somebody else in">

</div>

| Way | Works where | Speed | The server needs |
| --- | --- | --- | --- |
| 🚀 **HTTPS** | the network lets you reach your server on port 443 | full speed | nothing more |
| 💬 **WhatsApp** | WhatsApp works: a video call or, if calls are blocked, files and messages | several Mbps by call, more for long downloads (they also travel as files), less to very little by the others | a WhatsApp number |
| 🐢 **DNS** | nothing else gets out | slow | a domain name you own |

A server can offer all three or only some. The phone or computer tries them one by
one, the fastest first, and keeps the first that works. It looks again when the
network changes.

HTTPS here is an encrypted connection on the port websites use. Over TCP it begins as
one of the Chrome browser does, and anybody else who opens the server's address finds a
small web page, so networks that look for tunnels have less to go by. They can still
tell: the certificate is not from a public authority, for one. A network that only lets
chosen websites through will stop it.

## ⚠️ Read this first

- 🚫 **WhatsApp may ban the number.** It does not allow this kind of use. Prefer a
  number you can afford to lose.
- 🔒 **Only use a server you run yourself or fully trust.** Like any VPN, the
  server can see which sites you visit. A server linked to your own WhatsApp
  number could also read your messages.
- ⚖️ Check that you are allowed to do this on the network you are using. That is
  your responsibility.

## 🧰 What you need

- 🖥️ A Linux server with normal internet: any cheap VPS works.
- 📱 An Android phone (Android 8 or newer) or a Linux computer. (macOS and Windows: [not
  supported, but there is something to try](#macos-and-windows-not-supported-not-tested).)
- 💬 Only for the WhatsApp way: a WhatsApp number. Only for the DNS way: a domain name.

<a id="1-set-up-the-server"></a>

## 🖥️ 1. Set up the server

**1. Install it.** On the server:

```sh
curl -fLo fresta https://github.com/morkin1792/fresta/releases/latest/download/fresta-linux-amd64
chmod +x fresta
sudo ./fresta server install
```

(On an ARM server, use `fresta-linux-arm64` instead.)

**2. Answer its questions.**

- *How should clients reach this server?* Press Enter for all three ways, or type
  the ones you want, such as `1` for HTTPS only.
- *Subdomain*, only for DNS: a new name under a domain you own. If you own
  `example.com`, type `t.example.com`. You do not have to create it first: the end of
  the setup shows the two DNS records that do. Keep it to one letter, as a shorter name
  uploads a little faster. The domain's website and email are not affected.
- *Public IPv4 address*: press Enter if the one it found is right.
- *A QR code*, only for WhatsApp: on the phone, WhatsApp > Linked devices > Link a
  device, and scan it.

**3. Follow the steps it goes through with you.** Only what applies to you is shown:

- If your hosting company has a firewall, open TCP 443 and UDP 443 (HTTPS) and
  TCP 53 and UDP 53 (DNS) in its control panel. WhatsApp needs no open ports.
- Add the two DNS records it shows, ready to copy, where your domain is managed. It
  tests them and says which one is wrong, if any.
- Connect a phone or computer with the temporary one-time code it shows.

The server now runs by itself, also after a restart. For anything later there is a
menu:

```sh
sudo fresta
```

Or type the command yourself:

| Later | Command |
| --- | --- |
| Connect one more device, add or remove people, make admins | `sudo fresta server clients` |
| See who is connected, live | `sudo fresta server devices` |
| Test it, and see how to fix what does not work | `sudo fresta server check` |
| Go through the steps above again | `sudo fresta server next` |
| Add a way (HTTPS, WhatsApp, DNS) or turn one off, change the domain or address | `sudo fresta server setup`, and type all the ways you want |
| Update (your settings stay) | download the new version, then `sudo ./fresta server install` |
| Remove it (it can keep the settings) | `sudo fresta server uninstall` |
| See why something fails | `sudo journalctl -u fresta -n 100` |

**Updating is safe also when you are connected through this very server.** You are cut off
for a moment and connect again; if the new version does not work, the old one is put back by
itself.

**Already running it from the terminal, without installing it?** Stop it with Ctrl+C
and run `sudo ./fresta server install` as the same user. It finds that setup and offers to
use it, so WhatsApp stays linked.

**Do not want a service?** `sudo ./fresta server run` asks the same questions and runs in
the terminal until you close it. (`sudo` is for ports 443 and 53; WhatsApp alone does
not need it.)

<a id="2-connect-your-phone"></a>

## 📱 2. Connect your phone

1. Download `fresta-android.apk` from the [latest release](../../releases/latest)
   and open it on the phone. (If Android says it cannot be installed on this
   phone, use `fresta-android-32bit.apk`.)
2. Choose **With an access code (HTTPS or DNS tunneling)** and scan or paste the
   code from the server, or **With WhatsApp** and link it to the same number as the
   server. Set the other one up later in Settings: with both, it works in more places.
3. Tap the big button. It finds the fastest way that works by itself; to choose one,
   tap **Connection type**. To connect without opening the app, add its button to
   Android's quick settings: Settings > Quick settings button.

**Data used** > Details shows which apps used the most (Android 10 or newer), devices on
your hotspot included, and which sites each app or device used. On a rooted phone the
devices have their names there, otherwise their addresses. The list stays on the phone, and
only there, until you tap **Clear**.

Do the first setup while you still have normal internet.

## 💻 3. Or connect a Linux computer

```sh
curl -fLo fresta https://github.com/morkin1792/fresta/releases/latest/download/fresta-linux-amd64
chmod +x fresta
sudo ./fresta client connect
```

It asks how to get in: with an access code, or with WhatsApp, which shows a QR code to
scan. To add the other one later, or change it: `./fresta client login`.

This sends the whole computer through the tunnel. For only some programs, without `sudo`:
`./fresta client connect -socks 1080` offers a SOCKS5 proxy on `127.0.0.1:1080`, which you
set in those programs. Add `-vpn` to have both.

Commands for the server begin with `server`, those for your computer with `client`. In a
hurry, leave that word out: `fresta connect` and `fresta check` work too. `fresta help`
lists them all.

The WhatsApp login and this computer's key are saved in `~/.config/fresta`, so you do
this once. To move to another computer, move that folder; do not use a copy of
it on two computers, as WhatsApp would disconnect one or both.

### macOS and Windows: not supported, not tested

> **Warning:** these versions are not officially supported and nobody has tested them.
> They are built from the same code because it was easy to do, and may not work at all.

Download `fresta-macos-arm64-untested` (Apple processors), `fresta-macos-intel-untested`
or `fresta-windows-amd64-untested.exe` from the [latest release](../../releases/latest)
and run it in a terminal with `client connect`, or with `server run` to try the server.

- There is no `-vpn` and no `server install` there: the client only offers the SOCKS5 proxy on
  `127.0.0.1:1080`, which you set in the browser or system settings yourself.
- On Windows, the DNS way does not find the network's own DNS server. Give it with
  `-dns-resolver ADDRESS`.

## 👥 Clients: let other people and devices in

A client is anybody who may connect. There are two ways to let one in, and both get the same
internet:

- 🔑 **By a name**, like `maria`: you send them a temporary one-time code. Needs no WhatsApp.
- 💬 **By their WhatsApp number**: they link the app to their own WhatsApp. Works where only
  WhatsApp does too.

| From | How |
| --- | --- |
| 🖥️ The server | `sudo fresta server clients` |
| 📱 The app | Settings > **Clients**, which only admins see |
| 💻 A Linux computer | `./fresta client manage` |
| 💬 WhatsApp | on the server's own account, send yourself `/help` |

There you also see each client's devices, and can remove one device or the whole client. If a
lost device was linked to WhatsApp, unlink it in WhatsApp > Linked devices too.

**A new phone?** In the app: Settings > Your devices > **Move to a new device**. On Linux:
`./fresta client manage move`.

<a id="admins"></a>

### ⭐ Admins

| Who | Internet | The server itself, such as SSH | Add and remove clients | Make admins |
| --- | --- | --- | --- | --- |
| A client | ✅ | | | |
| An admin | ✅ | ✅ | ✅ | |
| The server's owner | ✅ | ✅ | ✅ | ✅ |

The owner is whoever has the server's terminal or its own WhatsApp account. The server checks
every request itself, so a changed app gains nothing. Being an admin opens the way to SSH;
logging in there still takes the server's own user and key.

## 📡 Share your phone's hotspot

Android keeps hotspot devices out of a VPN. There are two ways around that, both in the
app's Settings:

- **By a proxy**, on any phone: you type the host and port it shows into the other device.
- **Nothing to set (root)**, on a rooted phone: the devices on the hotspot, or on USB or
  Bluetooth sharing, go through the tunnel by themselves. It asks for root when you turn it
  on; KernelSU and APatch never ask, so there you allow Fresta in their own app.

## 🧅 Use it together with NordVPN or another VPN

Android allows one VPN app at a time, so there is a setting for this: Settings >
**Use together with another VPN**. Your other VPN then travels inside this
tunnel, so the owner of the tunnel's server no longer sees which sites you visit.

NordVPN's own app cannot do this, but two free apps can, with the files that
NordVPN and most other providers offer. The app shows the steps for both:

- [WireGuard](https://www.wireguard.com/install/), the easier one. For NordVPN the
  file is at Nord Account > NordVPN > Set up NordVPN manually. The `.zip` that the
  WireGuard app exports works too.
- [OpenVPN for Android](https://f-droid.org/packages/de.blinkt.openvpn/), with an
  OpenVPN (TCP) file.

While your other VPN is off, nothing on the phone uses the tunnel; the app says so.
Expect it to be slower than either one alone.

<a id="something-is-not-working"></a>

## 🛠️ Something is not working

- **The app says the server did not answer.** On the server, run
  `sudo fresta server check`. Update both sides to the same version.
- **WhatsApp has to be linked again.** WhatsApp removes linked devices that are not used, or
  whose main phone stays offline, for weeks. Fresta keeps its own login in use by itself; open
  WhatsApp on the main phone now and then. If you will not open Fresta for months, turn off
  "Pause app activity if unused" in Android's settings for the app. To link again: on a phone,
  Settings > Link WhatsApp; on a computer, `./fresta client login`; on the server,
  `sudo fresta server setup`.
- **Video calls are blocked here.** Some networks do that. Choose Files or Text
  only, or add an access code.
- **HTTPS does not connect on a public Wi-Fi, but DNS does.** Until you sign in on its
  page, such a network usually lets nothing else out. Choose Automatic, which goes on
  to DNS by itself.
- **The app does not take the code.** Update the app, then ask an admin for a new code.
- **The access code does not connect.** Run `sudo fresta server check` on the server. If all is
  good there, open port 443 and port 53, each for TCP and UDP, in the hosting company's firewall.
- **The check says a firewall blocks port 53.** It is usually the hosting company's. To
  see whether questions reach the server at all, run
  `sudo tcpdump -ni any udp port 53` there while you run the check in another terminal:
  if none from the internet show up, they are stopped before your server.
- **There is a WireGuard server on the same machine.** Both work. If its firewall rules
  send UDP 53 to WireGuard, fresta adds one rule of its own while it runs, and both use
  that port. If WireGuard has UDP 443, HTTPS goes over TCP 443.
- **The check names another program that has the port.** fresta does not take a port away
  from anything but WireGuard. Move that program to another port, or turn HTTPS or DNS
  off with `sudo fresta server setup`.
- **The connection drops with the screen off.** In the app: Settings > Keep
  running in the background > Allow.
- **Still stuck?** In the app, Settings > Share log, right after the problem.
  On the server: `journalctl -u fresta -n 100`. Look through a log before
  you post it in public: it can contain phone numbers and addresses.

## 🏗️ Build it yourself

```sh
CGO_ENABLED=0 go build -o fresta .   # only the server and computer client; needs Go
./build.sh                               # that and the Android app; android/build.sh lists what it needs
```

`./build.sh` gives each build a new version number, kept in the file `VERSION`. The
app shows its number at the bottom of Settings, the server and the computer client in
their menu.

The Android app is only built with your signing key: run `./android/make-key.sh` once
before, see the next section. It then is in `android/app/build/outputs/apk/release/`:
`app-arm64-v8a-release.apk` for most phones, `app-armeabi-v7a-release.apk` for old ones.

To put your own build on a server: `scp fresta USER@SERVER:`, then run
`sudo ./fresta server install` there.

On GitHub, every push to `main` is tested and built; the files are on the run's page,
under Artifacts, for trying out. The Android app is signed with the same key there, in a
release and by `./build.sh` on your computer, so each can update the others. Until GitHub
has the key, its builds stop with a message that says so.

### Publish your own copy

You need git and a GitHub account.

1. [Create a repository](https://github.com/new?name=fresta) with nothing in it, and push
   the code there:

   ```sh
   git remote add origin git@github.com:NAME/fresta.git
   git push -u origin main
   ```

2. Run `./android/make-key.sh` once. It makes the key that signs the Android app, and tells
   you the two things to do on GitHub's website: create a private repository to keep the key
   in, and give a copy of it to the build. Your own builds use it too. On another computer,
   run it again to get the key there.
3. On GitHub: Actions > Build > **Run workflow**. The files appear under Releases.

From then on, every push to `main` with a new number in the file `VERSION` publishes a
release by itself. `./build.sh` raises the number, and `./build.sh 0.2.0` sets it. A push
with a number that is published already changes nothing there.

## 🙏 Credits

- [wa-tunnel](https://github.com/aleixrodriala/wa-tunnel) by aleixrodriala:
  the project that showed internet traffic can travel through WhatsApp messages,
  and the inspiration for this one.
- [meowcaller](https://github.com/purpshell/meowcaller) and
  [hypermeow](https://github.com/polymorfa/hypermeow) by Rajeh Taher, and
  [whatsmeow](https://github.com/tulir/whatsmeow) by Tulir Asokan: WhatsApp calls
  and messages in Go. Changed copies are in this repository.
- [dnstt](https://www.bamsoftware.com/software/dnstt/) by David Fifield: the DNS
  tunnel. A changed copy is in this repository.
- [ZXing](https://github.com/zxing/zxing) and
  [zxing-android-embedded](https://github.com/journeyapps/zxing-android-embedded):
  reading QR codes.
- [tun2socks](https://github.com/xjasonlyu/tun2socks),
  [quic-go](https://github.com/quic-go/quic-go) and
  [sing-box](https://github.com/SagerNet/sing-box)'s libraries: the VPN and
  transport underneath.

## 📄 Licence

[GPL-3.0](LICENSE). The copies in `meowcaller/`, `hypermeow/` and `dnstt/` keep
their own licences, found in those folders.

Not affiliated with or endorsed by WhatsApp, Meta, NordVPN, OpenVPN or WireGuard. Their
names are used only to say what this works with.
