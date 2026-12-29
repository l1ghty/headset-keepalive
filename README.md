# Headset Keep-Alive

Keeps a wireless TV headset (built for the Sennheiser RS 120-W) from switching off or re-leveling its volume when a game goes quiet. After a stretch of silence it plays a soft, slow chord, a different one each time. While anything else is playing, it stays out of the way.

It has not been confirmed with the headset itself yet. If the headset still switches off, shorten the silence first, then raise the volume.

| Setting | Default |
|---|---|
| Silence before the sound | 30 s |
| Sound length | 8 s |
| Volume | −45 dB (−60 dB is near-inaudible) |
| Other sound counts from | −70 dB |

## Windows tray app

Download `HeadsetKeepAlive.exe` from the [latest release](../../releases/latest) and run it. Nothing else to install.

- Left-click the headphones icon to turn it on or off. It starts switched on.
- Right-click for the settings, **Start with Windows** and **Exit**.

The file isn't signed, so Windows may show a SmartScreen warning.

Build it yourself with Go 1.27 or later, from any system:

```bash
cd windows-tray
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H=windowsgui" -o HeadsetKeepAlive.exe .
```

## Omarchy bar plugin

A bar icon with the same toggle (left-click) and settings (right-click). It runs `keepalive.py` from `~/Documents/headset-keepalive`, so clone the repository there, or change `script` in `omarchy-plugin/Service.qml`.

```bash
git clone https://github.com/l1ghty/headset-keepalive ~/Documents/headset-keepalive
cp -r ~/Documents/headset-keepalive/omarchy-plugin ~/.config/omarchy/plugins/l1ght.headset-keepalive
omarchy bar put l1ght.headset-keepalive --section right
```

Toggle it from a hotkey with `omarchy-shell l1ght.headset-keepalive toggle`. Settings are saved in `~/.config/headset-keepalive.json`.

## Script only

`keepalive.py` needs only Python 3.12 or later. On Linux it uses `pacat` and `parec` (PipeWire or PulseAudio).

```bash
python3 keepalive.py --verbose
python3 keepalive.py --help
```

Optional ways to start it without the plugin or tray app; use only one at a time:

- `headset-keepalive.service`: systemd user service. Expects the script at `~/.local/bin/headset-keepalive.py`.
- `51-no-suspend.conf`: WirePlumber setting that keeps audio outputs from suspending.
- `start-keepalive-windows.bat`: runs the script on Windows without a console window.

## License

[MIT](LICENSE)
