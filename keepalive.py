#!/usr/bin/env python3
"""
headset-keepalive: play soft, slow chords in silence so a wireless TV
headset (e.g. Sennheiser RS 120-W) never sits in silence long enough to go
into standby or re-level its volume.

No dependencies beyond the Python standard library.
  Linux:   listens to the output (`parec` on its monitor) and only plays
           after --interval seconds without other sound; plays through
           `pacat` (PipeWire / PulseAudio), else `pw-cat` on a plain timer
  Windows: reads the default output's level meter (the volume mixer's, via
           ctypes/COM) and plays with the built-in `winsound` module;
           falls back to a plain timer if the meter can't be opened

Usage:
  python3 keepalive.py                         # 8 s chord after 30 s of silence
  python3 keepalive.py --verbose               # log each sound, for tuning
  python3 keepalive.py --always                # fixed timer instead
  python3 keepalive.py --interval 0            # play without pauses
  python3 keepalive.py --db -60                # near-inaudible
  python3 keepalive.py --device NAME           # Linux only: a specific sink
  python3 keepalive.py --wav out.wav           # write the chords as WAV and exit
"""
import argparse
import array
import math
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import wave

RATE = 48000
CHANNELS = 2

# Four soft chords in Hz, lowest note first; each sound plays the next one.
CHORDS = [
    (130.81, 196.00, 246.94, 293.66, 329.63),  # C major 9
    (110.00, 164.81, 196.00, 246.94, 261.63),  # A minor 9
    (87.31, 130.81, 164.81, 220.00, 261.63),   # F major 7
    (98.00, 146.83, 220.00, 246.94, 329.63),   # G 6/9
]


def swell(x: float) -> float:
    """Smooth ramp from 0 to 1."""
    x = max(0.0, min(1.0, x))
    return 0.5 - 0.5 * math.cos(math.pi * x)


def chord_pcm(db: float, length: float, chord: tuple) -> bytes:
    """A slow pad chord, stereo s16le, RMS at `db` dBFS. The notes drift in one
    after another and fade out together."""
    n = int(RATE * length)
    block = 64  # the envelope moves slowly, so it is interpolated per block
    env = []
    for k in range(n // block + 2):
        t = k * block / n
        out = swell((1 - t) / 0.45)
        env.append([swell((t - 0.05 * i) / 0.35) * out / (1 + 0.35 * i)
                    for i in range(len(chord))])
    chans = []
    for side in (-1, 1):  # slightly detuned left and right, for width
        ch = [0.0] * n
        for i, freq in enumerate(chord):
            w = 2 * math.pi * freq * (1 + side * 0.0008 * (1 + i % 3)) / RATE
            sin = math.sin
            for k in range(0, n, block):
                e, step = env[k // block][i], 0.0
                step = (env[k // block + 1][i] - e) / block
                for j in range(k, min(k + block, n)):
                    p = w * j
                    ch[j] += e * (sin(p) + 0.15 * sin(2 * p))
                    e += step
        chans.append(ch)
    rms = math.sqrt(sum(math.sumprod(c, c) for c in chans) / (2 * n)) or 1.0
    g = 10 ** (db / 20.0) * 32767.0 / rms
    pcm = array.array("h", bytes(n * CHANNELS * 2))
    for c, ch in enumerate(chans):
        pcm[c::2] = array.array("h", [max(-32768, min(32767, round(s * g))) for s in ch])
    if sys.byteorder != "little":
        pcm.byteswap()
    return pcm.tobytes()


def with_gaps(sounds: list, interval: float) -> bytes:
    """All sounds in a row, each followed by `interval` seconds of silence."""
    gap = bytes(int(RATE * interval) * CHANNELS * 2)
    return b"".join(s + gap for s in sounds)


def write_wav(path: str, pcm: bytes) -> None:
    with wave.open(path, "wb") as w:
        w.setnchannels(CHANNELS)
        w.setsampwidth(2)
        w.setframerate(RATE)
        w.writeframes(pcm)


def player_cmd(device: str | None) -> list:
    if shutil.which("pacat"):
        cmd = ["pacat", "--playback", "--raw", "--format=s16le",
               f"--rate={RATE}", f"--channels={CHANNELS}",
               "--client-name=headset-keepalive",
               "--stream-name=Headset keep-alive",
               "--latency-msec=200"]
        if device:
            cmd.append(f"--device={device}")
    elif shutil.which("pw-cat"):
        cmd = ["pw-cat", "--playback", "--raw", "--format=s16",
               f"--rate={RATE}", f"--channels={CHANNELS}",
               "--media-role=Music"]
        if device:
            cmd += ["--target", device]
        cmd.append("-")
    else:
        sys.exit("Neither pacat nor pw-cat found. Install libpulse or pipewire.")
    return cmd


def run_linux_loop(pcm: bytes, device: str | None) -> None:
    """Play `pcm` over and over (continuous mode, or --always)."""
    cmd = player_cmd(device)
    while True:  # restart the player if the audio server restarts
        proc = subprocess.Popen(cmd, stdin=subprocess.PIPE)
        try:
            while True:
                proc.stdin.write(pcm)
        except (BrokenPipeError, OSError):
            pass
        proc.wait()
        time.sleep(2)


class OutputListener(threading.Thread):
    """Reads the output's monitor and remembers when real sound last played.

    Our own bursts show up in the monitor too, so while a burst plays (and
    briefly after, for latency) only sound well above the burst level counts.
    """

    def __init__(self, device: str | None, threshold_db: float, burst_db: float):
        super().__init__(daemon=True)
        self.cmd = ["parec", "--raw", "--format=s16le", f"--rate={RATE}",
                    f"--channels={CHANNELS}", "--latency-msec=100",
                    "--client-name=headset-keepalive",
                    "--stream-name=Headset keep-alive listener",
                    f"--device={device + '.monitor' if device else '@DEFAULT_MONITOR@'}"]
        self.quiet = 10 ** (threshold_db / 20.0) * 32767.0
        self.loud = 10 ** ((burst_db + 10) / 20.0) * 32767.0
        self.last_sound = time.monotonic()
        self.ignore_own_until = 0.0  # set by the player around each burst

    def run(self) -> None:
        chunk = (RATE // 10) * CHANNELS * 2  # 100 ms
        while True:
            proc = subprocess.Popen(self.cmd, stdout=subprocess.PIPE,
                                    stderr=subprocess.DEVNULL)
            while True:
                data = proc.stdout.read(chunk)
                if not data:
                    break
                a = array.array("h", data[: len(data) // 2 * 2])
                if sys.byteorder != "little":
                    a.byteswap()
                rms = math.sqrt(math.sumprod(a, a) / max(len(a), 1))
                now = time.monotonic()
                limit = self.loud if now < self.ignore_own_until else self.quiet
                if rms > limit:
                    self.last_sound = now
            proc.wait()
            time.sleep(2)


def run_linux_smart(sounds: list, interval: float, device: str | None,
                    threshold_db: float, burst_db: float, verbose: bool) -> None:
    """Play a burst only after `interval` seconds without any other sound."""
    if not shutil.which("parec"):
        print("parec not found: playing on a timer instead.", flush=True)
        run_linux_loop(with_gaps(sounds, interval), device)
        return
    listener = OutputListener(device, threshold_db, burst_db)
    listener.start()
    cmd = player_cmd(device)
    step = (RATE // 10) * CHANNELS * 2  # write 100 ms at a time
    silence = bytes(step)
    burst_secs = len(sounds[0]) / (RATE * CHANNELS * 2)
    last_burst = time.monotonic()
    while True:  # restart the player if the audio server restarts
        proc = subprocess.Popen(cmd, stdin=subprocess.PIPE)
        try:
            while True:
                now = time.monotonic()
                if now - max(listener.last_sound, last_burst) >= interval:
                    listener.ignore_own_until = now + burst_secs + 1.0
                    last_burst = now + burst_secs  # silence counts from its end
                    if verbose:
                        print(time.strftime("%H:%M:%S"), "sound", flush=True)
                    burst = sounds[0]
                    sounds = sounds[1:] + [burst]
                    for i in range(0, len(burst), step):
                        proc.stdin.write(burst[i:i + step])
                else:
                    # zeros keep the stream open; the player's buffer paces us
                    proc.stdin.write(silence)
        except (BrokenPipeError, OSError):
            pass
        proc.wait()
        time.sleep(2)


class WindowsMeter:
    """Peak level of the default output, read from Windows' own audio meter
    (the one the volume mixer shows) through COM, with ctypes only."""

    CLSID_ENUMERATOR = "BCDE0395-E52F-467C-8E3D-C4579291692E"  # MMDeviceEnumerator
    IID_ENUMERATOR = "A95664D2-9614-4F35-A746-DE8DB63617E6"    # IMMDeviceEnumerator
    IID_METER = "C02216F6-8C67-4B5B-9D00-D008E73E0064"         # IAudioMeterInformation
    CLSCTX_ALL = 0x17
    REOPEN_SECONDS = 5  # re-open regularly so a switched default device is followed

    def __init__(self) -> None:
        import ctypes
        import uuid
        self.ct = ctypes

        class GUID(ctypes.Structure):
            _fields_ = [("Data1", ctypes.c_uint32), ("Data2", ctypes.c_uint16),
                        ("Data3", ctypes.c_uint16), ("Data4", ctypes.c_uint8 * 8)]

        def guid(s: str) -> GUID:
            return GUID.from_buffer_copy(uuid.UUID(s).bytes_le)

        self.GUID = GUID
        self.iid_meter = guid(self.IID_METER)
        ole32 = ctypes.OleDLL("ole32")  # raises OSError on a failed HRESULT
        ole32.CoInitializeEx(None, 0)
        self.enum = ctypes.c_void_p()
        ole32.CoCreateInstance(ctypes.byref(guid(self.CLSID_ENUMERATOR)), None,
                               self.CLSCTX_ALL,
                               ctypes.byref(guid(self.IID_ENUMERATOR)),
                               ctypes.byref(self.enum))
        self.meter = None
        self.get_peak = None
        self.opened = 0.0

    def _method(self, obj, index: int, restype, *argtypes):
        """Function at vtable slot `index` of COM object `obj`."""
        ct = self.ct
        vtable = ct.cast(obj, ct.POINTER(ct.POINTER(ct.c_void_p)))[0]
        return ct.WINFUNCTYPE(restype, ct.c_void_p, *argtypes)(vtable[index])

    def _release(self, obj) -> None:
        self._method(obj, 2, self.ct.c_uint32)(obj)  # IUnknown::Release

    def _open(self) -> None:
        ct = self.ct
        if self.meter:
            self._release(self.meter)
            self.meter = self.get_peak = None
        device = ct.c_void_p()
        # IMMDeviceEnumerator::GetDefaultAudioEndpoint(eRender=0, eConsole=0, &device)
        self._method(self.enum, 4, ct.HRESULT, ct.c_int, ct.c_int,
                     ct.POINTER(ct.c_void_p))(self.enum, 0, 0, ct.byref(device))
        try:
            meter = ct.c_void_p()
            # IMMDevice::Activate(&IID_IAudioMeterInformation, CLSCTX_ALL, NULL, &meter)
            self._method(device, 3, ct.HRESULT, ct.POINTER(self.GUID), ct.c_uint32,
                         ct.c_void_p, ct.POINTER(ct.c_void_p))(
                device, ct.byref(self.iid_meter), self.CLSCTX_ALL, None,
                ct.byref(meter))
        finally:
            self._release(device)
        self.meter = meter
        # IAudioMeterInformation::GetPeakValue(&peak)
        self.get_peak = self._method(meter, 3, ct.HRESULT, ct.POINTER(ct.c_float))
        self.opened = time.monotonic()

    def peak(self) -> float:
        """Current peak, 0.0 to 1.0 of full scale; 0.0 if there is no output."""
        ct = self.ct
        try:
            if not self.meter or time.monotonic() - self.opened > self.REOPEN_SECONDS:
                self._open()
            value = ct.c_float()
            self.get_peak(self.meter, ct.byref(value))
            return value.value
        except OSError:
            self.opened = 0.0  # no output device right now; try again next time
            return 0.0


def run_windows_smart(sounds: list, interval: float,
                      threshold_db: float, burst_db: float, verbose: bool) -> None:
    """Play a burst only after `interval` seconds without any other sound."""
    import winsound
    try:
        meter = WindowsMeter()
    except OSError as e:
        print(f"Windows audio meter unavailable ({e}): playing on a timer "
              "instead.", flush=True)
        run_windows(with_gaps(sounds, interval))
        return
    paths = []
    for i, sound in enumerate(sounds):
        paths.append(os.path.join(tempfile.gettempdir(), f"headset-keepalive-{i}.wav"))
        write_wav(paths[i], sound)
    quiet = 10 ** (threshold_db / 20.0)
    # our own burst shows up in the meter too: its peak sits about 14 dB over
    # its RMS level, so during a burst only sound well above that counts
    loud = 10 ** ((burst_db + 20) / 20.0)
    burst_secs = len(sounds[0]) / (RATE * CHANNELS * 2)
    last_sound = last_burst = time.monotonic()
    ignore_own_until = 0.0
    while True:
        now = time.monotonic()
        if meter.peak() > (loud if now < ignore_own_until else quiet):
            last_sound = now
        if now - max(last_sound, last_burst) >= interval:
            last_burst = now + burst_secs  # silence counts from its end
            ignore_own_until = now + burst_secs + 1.0
            if verbose:
                print(time.strftime("%H:%M:%S"), "sound", flush=True)
            winsound.PlaySound(paths[0], winsound.SND_FILENAME | winsound.SND_ASYNC
                               | winsound.SND_NODEFAULT)
            paths = paths[1:] + paths[:1]
        time.sleep(0.05)


def run_windows(pcm: bytes) -> None:
    import winsound
    path = os.path.join(tempfile.gettempdir(), "headset-keepalive.wav")
    write_wav(path, pcm)
    winsound.PlaySound(path, winsound.SND_FILENAME | winsound.SND_ASYNC
                       | winsound.SND_LOOP | winsound.SND_NODEFAULT)
    try:
        while True:
            time.sleep(3600)
    finally:
        winsound.PlaySound(None, 0)


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--interval", type=float, default=30.0,
                    help="seconds without other sound before the sound plays; with "
                         "--always, always wait this long (default 30; "
                         "0 = play without pauses)")
    ap.add_argument("--burst", type=float, default=8.0,
                    help="length of each sound in seconds (default 8)")
    ap.add_argument("--db", type=float, default=-45.0,
                    help="volume, RMS in dBFS (default -45; -60 is near-inaudible)")
    ap.add_argument("--device", help="Linux: sink name (see `pactl list short sinks`)")
    ap.add_argument("--threshold", type=float, default=-70.0,
                    help="other sound above this dBFS level counts as playing "
                         "and holds the sound back (default -70)")
    ap.add_argument("--always", action="store_true",
                    help="play on a fixed timer, even over other sound")
    ap.add_argument("--verbose", action="store_true",
                    help="print a line each time the sound plays")
    ap.add_argument("--wav", metavar="PATH", help="write all four chords as a WAV and exit")
    a = ap.parse_args()
    if not -90 <= a.db <= -20:
        sys.exit("--db must be between -90 and -20")
    if a.interval < 0 or a.interval > 600:
        sys.exit("--interval must be between 0 and 600 seconds")
    if not 0.2 <= a.burst <= 60:
        sys.exit("--burst must be between 0.2 and 60 seconds")

    # exit at once on Ctrl+C / stop; the players see EOF and quit by themselves
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: os._exit(0))
    sounds = [chord_pcm(a.db, a.burst, chord) for chord in CHORDS]

    if a.wav:
        write_wav(a.wav, b"".join(sounds))
        print(f"wrote {a.wav}")
        return
    smart = a.interval > 0 and not a.always
    if a.interval <= 0:
        mode = "continuous"
    elif smart:
        mode = f"{a.burst:g} s after {a.interval:g} s without other sound"
    else:
        mode = f"{a.burst:g} s, then {a.interval:g} s pause"
    print(f"headset-keepalive: soft chords at {a.db:g} dBFS, {mode}. "
          "Ctrl+C to stop.", flush=True)
    try:
        if os.name == "nt" and smart:
            run_windows_smart(sounds, a.interval, a.threshold, a.db, a.verbose)
        elif os.name == "nt":
            run_windows(with_gaps(sounds, a.interval))
        elif smart:
            run_linux_smart(sounds, a.interval, a.device, a.threshold, a.db,
                            a.verbose)
        else:
            run_linux_loop(with_gaps(sounds, a.interval), a.device)
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
