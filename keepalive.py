#!/usr/bin/env python3
"""
headset-keepalive: play short, near-inaudible noise bursts so a wireless TV
headset (e.g. Sennheiser RS 120-W) never sits in silence long enough to go
into standby or re-level its volume.

No dependencies beyond the Python standard library.
  Linux:   listens to the output (`parec` on its monitor) and only plays a
           burst after --interval seconds without other sound; plays through
           `pacat` (PipeWire / PulseAudio), else `pw-cat` on a plain timer
  Windows: reads the default output's level meter (the volume mixer's, via
           ctypes/COM) and plays bursts with the built-in `winsound` module;
           falls back to a plain timer if the meter can't be opened

Usage:
  python3 keepalive.py                         # 2 s burst after 30 s of silence
  python3 keepalive.py --verbose               # log each burst, for tuning
  python3 keepalive.py --always                # fixed timer instead
  python3 keepalive.py --interval 10 --burst 1 # more often, shorter
  python3 keepalive.py --interval 0            # continuous noise, no gaps
  python3 keepalive.py --db -66                # quieter
  python3 keepalive.py --color brown           # deeper rumble instead of pink
  python3 keepalive.py --device NAME           # Linux only: a specific sink
  python3 keepalive.py --wav out.wav           # write one cycle as WAV and exit
"""
import argparse
import array
import math
import os
import random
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
CONTINUOUS_SECONDS = 10  # loop length in continuous mode; repeats are inaudible
FADE_SECONDS = 0.05      # fade each burst in and out so it never clicks


def make_noise(color: str, n: int, seed: int) -> list:
    """Return n mono float samples of the requested noise colour (unscaled)."""
    rnd = random.Random(seed)
    out = [0.0] * n
    if color == "white":
        for i in range(n):
            out[i] = rnd.uniform(-1.0, 1.0)
    elif color == "brown":
        last = 0.0
        for i in range(n):
            last = (last + 0.02 * rnd.uniform(-1.0, 1.0)) / 1.02
            out[i] = last
    else:  # pink, Paul Kellet's refined filter
        b0 = b1 = b2 = b3 = b4 = b5 = b6 = 0.0
        for i in range(n):
            w = rnd.uniform(-1.0, 1.0)
            b0 = 0.99886 * b0 + w * 0.0555179
            b1 = 0.99332 * b1 + w * 0.0750759
            b2 = 0.96900 * b2 + w * 0.1538520
            b3 = 0.86650 * b3 + w * 0.3104856
            b4 = 0.55000 * b4 + w * 0.5329522
            b5 = -0.7616 * b5 - w * 0.0168980
            out[i] = b0 + b1 + b2 + b3 + b4 + b5 + b6 + w * 0.5362
            b6 = w * 0.115926
    mean = sum(out) / n  # remove DC so the transmitter sees no offset
    return [s - mean for s in out]


def noise_pcm(db: float, color: str, n: int, fade: bool) -> array.array:
    """Interleaved stereo s16 samples, RMS at `db` dBFS, optionally faded."""
    target = 10 ** (db / 20.0) * 32767.0
    fade_n = min(int(RATE * FADE_SECONDS), n // 2) if fade else 0
    chans = []
    for seed in (1, 2):
        ch = make_noise(color, n, seed)
        g = target / (math.sqrt(sum(s * s for s in ch) / n) or 1.0)
        for i in range(n):
            s = ch[i] * g
            if i < fade_n:
                s *= 0.5 - 0.5 * math.cos(math.pi * i / fade_n)
            elif i >= n - fade_n:
                s *= 0.5 - 0.5 * math.cos(math.pi * (n - 1 - i) / fade_n)
            ch[i] = max(-32768, min(32767, int(round(s))))
        chans.append(ch)
    pcm = array.array("h")
    for l, r in zip(*chans):
        pcm.append(l)
        pcm.append(r)
    return pcm


def build_cycle(db: float, color: str, interval: float, burst: float) -> bytes:
    """One loop of audio: a burst followed by silence, or plain noise."""
    if interval <= 0:
        pcm = noise_pcm(db, color, RATE * CONTINUOUS_SECONDS, fade=False)
    else:
        pcm = noise_pcm(db, color, int(RATE * burst), fade=True)
        gap = int(RATE * interval) - int(RATE * burst)
        pcm.extend(array.array("h", bytes(gap * CHANNELS * 2)))
    if sys.byteorder != "little":
        pcm.byteswap()
    return pcm.tobytes()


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


def run_linux_smart(burst: bytes, interval: float, device: str | None,
                    threshold_db: float, burst_db: float, verbose: bool) -> None:
    """Play a burst only after `interval` seconds without any other sound."""
    if not shutil.which("parec"):
        print("parec not found: playing bursts on a timer instead.", flush=True)
        run_linux_loop(burst + bytes(int(RATE * interval) * CHANNELS * 2
                                     - len(burst)), device)
        return
    listener = OutputListener(device, threshold_db, burst_db)
    listener.start()
    cmd = player_cmd(device)
    step = (RATE // 10) * CHANNELS * 2  # write 100 ms at a time
    silence = bytes(step)
    burst_secs = len(burst) / (RATE * CHANNELS * 2)
    last_burst = time.monotonic()
    while True:  # restart the player if the audio server restarts
        proc = subprocess.Popen(cmd, stdin=subprocess.PIPE)
        try:
            while True:
                now = time.monotonic()
                if now - max(listener.last_sound, last_burst) >= interval:
                    listener.ignore_own_until = now + burst_secs + 1.0
                    last_burst = now
                    if verbose:
                        print(time.strftime("%H:%M:%S"), "burst", flush=True)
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


def run_windows_smart(burst: bytes, fallback_cycle: bytes, interval: float,
                      threshold_db: float, burst_db: float, verbose: bool) -> None:
    """Play a burst only after `interval` seconds without any other sound."""
    import winsound
    try:
        meter = WindowsMeter()
    except OSError as e:
        print(f"Windows audio meter unavailable ({e}): playing bursts on a timer "
              "instead.", flush=True)
        run_windows(fallback_cycle)
        return
    path = os.path.join(tempfile.gettempdir(), "headset-keepalive-burst.wav")
    write_wav(path, burst)
    quiet = 10 ** (threshold_db / 20.0)
    # our own burst shows up in the meter too: its peak sits about 14 dB over
    # its RMS level, so during a burst only sound well above that counts
    loud = 10 ** ((burst_db + 20) / 20.0)
    burst_secs = len(burst) / (RATE * CHANNELS * 2)
    last_sound = last_burst = time.monotonic()
    ignore_own_until = 0.0
    while True:
        now = time.monotonic()
        if meter.peak() > (loud if now < ignore_own_until else quiet):
            last_sound = now
        if now - max(last_sound, last_burst) >= interval:
            last_burst = now
            ignore_own_until = now + burst_secs + 1.0
            if verbose:
                print(time.strftime("%H:%M:%S"), "burst", flush=True)
            winsound.PlaySound(path, winsound.SND_FILENAME | winsound.SND_ASYNC
                               | winsound.SND_NODEFAULT)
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
                    help="seconds without other sound before a burst plays; with "
                         "--always, seconds from burst to burst (default 30; "
                         "0 = continuous noise)")
    ap.add_argument("--burst", type=float, default=2.0,
                    help="length of each burst in seconds (default 2)")
    ap.add_argument("--db", type=float, default=-60.0,
                    help="noise RMS level in dBFS (default -60; try -50 to -70)")
    ap.add_argument("--color", choices=["pink", "brown", "white"], default="pink")
    ap.add_argument("--device", help="Linux: sink name (see `pactl list short sinks`)")
    ap.add_argument("--threshold", type=float, default=-70.0,
                    help="other sound above this dBFS level counts as playing "
                         "and holds bursts back (default -70)")
    ap.add_argument("--always", action="store_true",
                    help="play bursts on a fixed timer, even over other sound")
    ap.add_argument("--verbose", action="store_true",
                    help="print a line each time a burst plays")
    ap.add_argument("--wav", metavar="PATH", help="write one cycle as a WAV and exit")
    a = ap.parse_args()
    if not -90 <= a.db <= -20:
        sys.exit("--db must be between -90 and -20")
    if a.interval < 0 or a.interval > 600:
        sys.exit("--interval must be between 0 and 600 seconds")
    if a.interval > 0 and not 0.2 <= a.burst < a.interval:
        sys.exit("--burst must be at least 0.2 s and shorter than --interval")

    # exit at once on Ctrl+C / stop; the players see EOF and quit by themselves
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: os._exit(0))
    pcm = build_cycle(a.db, a.color, a.interval, a.burst)

    if a.wav:
        write_wav(a.wav, pcm)
        print(f"wrote {a.wav}")
        return
    smart = a.interval > 0 and not a.always
    if a.interval <= 0:
        mode = "continuous"
    elif smart:
        mode = f"{a.burst:g} s burst after {a.interval:g} s without other sound"
    else:
        mode = f"{a.burst:g} s burst every {a.interval:g} s"
    print(f"headset-keepalive: {a.color} noise at {a.db:g} dBFS, {mode}. "
          "Ctrl+C to stop.", flush=True)
    burst = pcm[: int(RATE * a.burst) * CHANNELS * 2]
    try:
        if os.name == "nt" and smart:
            run_windows_smart(burst, pcm, a.interval, a.threshold, a.db, a.verbose)
        elif os.name == "nt":
            run_windows(pcm)
        elif smart:
            run_linux_smart(burst, a.interval, a.device, a.threshold, a.db,
                            a.verbose)
        else:
            run_linux_loop(pcm, a.device)
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
