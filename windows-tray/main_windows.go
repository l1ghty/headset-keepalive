package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const appName = "Headset Keep-Alive"

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")

	pAppendMenu       = user32.NewProc("AppendMenuW")
	pCreateIcon       = user32.NewProc("CreateIconFromResourceEx")
	pCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	pCreateWindowEx   = user32.NewProc("CreateWindowExW")
	pDefWindowProc    = user32.NewProc("DefWindowProcW")
	pDestroyMenu      = user32.NewProc("DestroyMenu")
	pDispatchMessage  = user32.NewProc("DispatchMessageW")
	pGetCursorPos     = user32.NewProc("GetCursorPos")
	pGetMessage       = user32.NewProc("GetMessageW")
	pGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	pMessageBox       = user32.NewProc("MessageBoxW")
	pPostMessage      = user32.NewProc("PostMessageW")
	pPostQuitMessage  = user32.NewProc("PostQuitMessage")
	pRegisterClassEx  = user32.NewProc("RegisterClassExW")
	pRegisterMessage  = user32.NewProc("RegisterWindowMessageW")
	pSetDPIAware      = user32.NewProc("SetProcessDPIAware")
	pSetForeground    = user32.NewProc("SetForegroundWindow")
	pTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	pNotifyIcon       = shell32.NewProc("Shell_NotifyIconW")
	pCreateMutex      = kernel32.NewProc("CreateMutexW")
	pGetModuleHandle  = kernel32.NewProc("GetModuleHandleW")
	pRegGetValue      = advapi32.NewProc("RegGetValueW")
	pRegSetKeyValue   = advapi32.NewProc("RegSetKeyValueW")
	pRegDeleteValue   = advapi32.NewProc("RegDeleteKeyValueW")
	pCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	pCoCreateInstance = ole32.NewProc("CoCreateInstance")
	pPlaySound        = winmm.NewProc("PlaySoundW")
)

func wide(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return new(uint16)
	}
	return p
}

// ---------- audio ----------

type guid struct {
	a    uint32
	b, c uint16
	d    [8]byte
}

var (
	clsidEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidEnumerator   = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidMeter        = guid{0xC02216F6, 0x8C67, 0x4B5B, [8]byte{0x9D, 0x00, 0xD0, 0x08, 0xE7, 0x3E, 0x00, 0x64}}
)

const clsctxAll = 0x17

type comObject struct{ vtable *[8]uintptr }

func failed(hr uintptr) bool { return int32(hr) < 0 }

func (o *comObject) release() {
	syscall.SyscallN(o.vtable[2], uintptr(unsafe.Pointer(o)))
}

// meter reads the level of the default output, as the volume mixer shows it.
type meter struct {
	enum, dev *comObject // dev is the IAudioMeterInformation
	opened    time.Time
}

func (m *meter) open() {
	if m.dev != nil {
		m.dev.release()
		m.dev = nil
	}
	if m.enum == nil {
		hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, clsctxAll,
			uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&m.enum)))
		if failed(hr) || m.enum == nil {
			m.enum = nil
			return
		}
	}
	var device *comObject
	// IMMDeviceEnumerator::GetDefaultAudioEndpoint(eRender, eConsole, &device)
	hr, _, _ := syscall.SyscallN(m.enum.vtable[4], uintptr(unsafe.Pointer(m.enum)),
		0, 0, uintptr(unsafe.Pointer(&device)))
	if failed(hr) || device == nil {
		return
	}
	defer device.release()
	// IMMDevice::Activate(IID_IAudioMeterInformation, CLSCTX_ALL, NULL, &meter)
	hr, _, _ = syscall.SyscallN(device.vtable[3], uintptr(unsafe.Pointer(device)),
		uintptr(unsafe.Pointer(&iidMeter)), clsctxAll, 0, uintptr(unsafe.Pointer(&m.dev)))
	if failed(hr) {
		m.dev = nil
	}
}

func (m *meter) peak(now time.Time) float64 {
	// Reopened regularly, so a change of output device is followed.
	if now.Sub(m.opened) > 5*time.Second {
		m.opened = now
		m.open()
	}
	if m.dev == nil {
		return 0
	}
	var v float32
	hr, _, _ := syscall.SyscallN(m.dev.vtable[3], uintptr(unsafe.Pointer(m.dev)),
		uintptr(unsafe.Pointer(&v)))
	if failed(hr) {
		m.opened = time.Time{}
		return 0
	}
	return float64(v)
}

var (
	enabled atomic.Bool
	current atomic.Pointer[settings] // replaced as a whole on every change
)

func audioLoop() {
	runtime.LockOSThread()
	pCoInitializeEx.Call(0, 0)
	const async, noDefault, memory = 0x1, 0x2, 0x4
	var (
		m    meter
		used *settings
		g    *gate
		wavs [][]byte
		next int
	)
	wasOn := false
	for ; ; time.Sleep(50 * time.Millisecond) {
		on, want := enabled.Load(), current.Load()
		if want != used || (wasOn && !on) {
			pPlaySound.Call(0, 0, 0) // cut off a burst that is playing
		}
		if want != used {
			used, g, wavs = want, newGate(*want), nil
			for _, c := range chords {
				wavs = append(wavs, chordWAV(seconds(want.burst), want.db, c))
			}
			wasOn = false
		}
		now := time.Now()
		if on && !wasOn {
			g.reset(now)
		}
		wasOn = on
		if on && g.step(now, m.peak(now)) {
			pPlaySound.Call(uintptr(unsafe.Pointer(&wavs[next][0])), 0, async|noDefault|memory)
			next = (next + 1) % len(wavs)
		}
	}
}

// ---------- registry: settings and start with Windows ----------

const (
	hkcu        = 0x80000001
	runKey      = `Software\Microsoft\Windows\CurrentVersion\Run`
	settingsKey = `Software\HeadsetKeepAlive`
)

func readString(key, name string) string {
	buf := make([]uint16, 2048)
	size := uint32(len(buf) * 2)
	const rrfString = 0x2
	r, _, _ := pRegGetValue.Call(hkcu, uintptr(unsafe.Pointer(wide(key))), uintptr(unsafe.Pointer(wide(name))),
		rrfString, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r != 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

func writeString(key, name, value string) bool {
	data, err := syscall.UTF16FromString(value)
	if err != nil {
		return false
	}
	const regSZ = 1
	r, _, _ := pRegSetKeyValue.Call(hkcu, uintptr(unsafe.Pointer(wide(key))), uintptr(unsafe.Pointer(wide(name))),
		regSZ, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)*2))
	return r == 0
}

func change(s settings) {
	current.Store(&s)
	if !writeString(settingsKey, "SoundSettings", s.String()) {
		fail("Couldn't save the settings.")
	}
}

func startCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return `"` + exe + `"`
}

func startsWithWindows() bool {
	command := readString(runKey, appName)
	return command != "" && command == startCommand()
}

func setStartWithWindows(on bool) {
	ok := false
	if on {
		ok = writeString(runKey, appName, startCommand())
	} else {
		r, _, _ := pRegDeleteValue.Call(hkcu, uintptr(unsafe.Pointer(wide(runKey))), uintptr(unsafe.Pointer(wide(appName))))
		ok = r == 0
	}
	if !ok {
		fail("Couldn't change the autostart setting.")
	}
}

// ---------- tray ----------

type wndClassEx struct {
	size, style                        uint32
	wndProc                            uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	iconSm                             uintptr
}

type point struct{ x, y int32 }

type message struct {
	hwnd           uintptr
	msg            uint32
	wParam, lParam uintptr
	time           uint32
	pt             point
	private        uint32
}

type notifyIconData struct {
	size             uint32
	hwnd             uintptr
	id, flags        uint32
	callback         uint32
	icon             uintptr
	tip              [128]uint16
	state, stateMask uint32
	info             [256]uint16
	version          uint32
	infoTitle        [64]uint16
	infoFlags        uint32
	item             guid
	balloonIcon      uintptr
}

// The build fails if a struct doesn't have the size 64-bit Windows expects.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(wndClassEx{})-80]
	_ = [1]struct{}{}[unsafe.Sizeof(message{})-48]
	_ = [1]struct{}{}[unsafe.Sizeof(notifyIconData{})-976]
)

const (
	wmDestroy     = 0x0002
	wmNull        = 0x0000
	wmLButtonUp   = 0x0202
	wmRButtonUp   = 0x0205
	wmTray        = 0x8001
	nimAdd        = 0
	nimModify     = 1
	nimDelete     = 2
	cmdToggle     = 1
	cmdAutostart  = 2
	cmdExit       = 3
	cmdDefaults   = 4
	cmdOptions    = 100 // plus 20 per option, plus the value's index
	mfPopup       = 0x10
	mfChecked     = 0x8
	mfSeparator   = 0x800
	tpmRightAlign = 0x8
	tpmRightClick = 0x2
	tpmReturnCmd  = 0x100
)

var (
	hwnd            uintptr
	iconOn, iconOff uintptr
	taskbarCreated  uintptr
)

func makeIcon(on bool) uintptr {
	size, _, _ := pGetSystemMetrics.Call(49) // SM_CXSMICON
	if size == 0 {
		size = 16
	}
	res := iconResource(drawIcon(int(size), on))
	h, _, _ := pCreateIcon.Call(uintptr(unsafe.Pointer(&res[0])), uintptr(len(res)), 1, 0x00030000, size, size, 0)
	return h
}

func tray(action uintptr) {
	d := notifyIconData{hwnd: hwnd, id: 1, flags: 1 | 2 | 4, callback: wmTray, icon: iconOff}
	d.size = uint32(unsafe.Sizeof(d))
	tip := appName + ": off"
	if enabled.Load() {
		d.icon, tip = iconOn, appName+": on"
	}
	text, _ := syscall.UTF16FromString(tip)
	copy(d.tip[:], text)
	pNotifyIcon.Call(action, uintptr(unsafe.Pointer(&d)))
}

func toggle() {
	enabled.Store(!enabled.Load())
	tray(nimModify)
}

func showMenu() {
	menu, _, _ := pCreatePopupMenu.Call()
	defer pDestroyMenu.Call(menu)
	add := func(menu, id uintptr, checked bool, label string) {
		var flags uintptr
		if checked {
			flags = mfChecked
		}
		pAppendMenu.Call(menu, flags, id, uintptr(unsafe.Pointer(wide(label))))
	}
	separator := func() { pAppendMenu.Call(menu, mfSeparator, 0, 0) }
	autostart, chosen := startsWithWindows(), *current.Load()
	add(menu, cmdToggle, enabled.Load(), "Keep headset awake")
	separator()
	for i, o := range options {
		sub, _, _ := pCreatePopupMenu.Call() // destroyed with its parent
		value := *o.field(&chosen)
		for j, v := range o.values {
			add(sub, uintptr(cmdOptions+20*i+j), v == value, fmt.Sprintf("%g %s", v, o.unit))
		}
		label := fmt.Sprintf("%s: %g %s", o.title, value, o.unit)
		pAppendMenu.Call(menu, mfPopup, sub, uintptr(unsafe.Pointer(wide(label))))
	}
	add(menu, cmdDefaults, false, "Reset to defaults")
	separator()
	add(menu, cmdAutostart, autostart, "Start with Windows")
	add(menu, cmdExit, false, "Exit")

	var p point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	pSetForeground.Call(hwnd) // or the menu wouldn't close on a click elsewhere
	cmd, _, _ := pTrackPopupMenu.Call(menu, tpmRightAlign|tpmRightClick|tpmReturnCmd,
		uintptr(p.x), uintptr(p.y), 0, hwnd, 0)
	pPostMessage.Call(hwnd, wmNull, 0, 0)
	switch cmd {
	case cmdToggle:
		toggle()
	case cmdAutostart:
		setStartWithWindows(!autostart)
	case cmdDefaults:
		change(defaults)
	case cmdExit:
		tray(nimDelete)
		pPostQuitMessage.Call(0)
	default:
		if n := int(cmd) - cmdOptions; n >= 0 {
			o := options[n/20]
			*o.field(&chosen) = o.values[n%20]
			change(chosen)
		}
	}
}

func wndProc(h, msg, wParam, lParam uintptr) uintptr {
	switch {
	case msg == wmTray && lParam == wmLButtonUp:
		toggle()
	case msg == wmTray && lParam == wmRButtonUp:
		showMenu()
	case msg == taskbarCreated && taskbarCreated != 0: // Explorer (re)started
		tray(nimAdd)
	case msg == wmDestroy:
		tray(nimDelete)
		pPostQuitMessage.Call(0)
	default:
		r, _, _ := pDefWindowProc.Call(h, msg, wParam, lParam)
		return r
	}
	return 0
}

func fail(text string) {
	pMessageBox.Call(0, uintptr(unsafe.Pointer(wide(text))), uintptr(unsafe.Pointer(wide(appName))), 0x10)
}

func main() {
	runtime.LockOSThread() // windows belong to the thread that made them

	// Values given on the command line are saved, like a choice in the menu.
	s := parseSettings(readString(settingsKey, "SoundSettings"))
	if old := readString(settingsKey, "Settings"); old != "" && readString(settingsKey, "SoundSettings") == "" {
		// Version 1.0 played noise; its length and volume don't suit chords.
		v1 := parseSettings(old)
		s.interval, s.threshold = v1.interval, v1.threshold
	}
	saved := s
	flag.Float64Var(&s.interval, "interval", s.interval, "seconds of silence before the sound")
	flag.Float64Var(&s.burst, "burst", s.burst, "length of the sound in seconds")
	flag.Float64Var(&s.db, "db", s.db, "volume in dBFS")
	flag.Float64Var(&s.threshold, "threshold", s.threshold, "other sound above this level counts")
	flag.Parse()
	if !s.valid() {
		fail("Invalid settings. Allowed: --db and --threshold -90 to -20, --burst 0.2 to 60, --interval 1 to 600.")
		os.Exit(2)
	}

	_, _, err := pCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(wide("HeadsetKeepAliveTray"))))
	if err == syscall.ERROR_ALREADY_EXISTS {
		return // already in the tray
	}
	pSetDPIAware.Call()

	current.Store(&s)
	if s != saved {
		change(s)
	}
	enabled.Store(true) // starts switched on
	go audioLoop()

	instance, _, _ := pGetModuleHandle.Call(0)
	class := wide("HeadsetKeepAliveTray")
	wc := wndClassEx{wndProc: syscall.NewCallback(wndProc), instance: instance, className: class}
	wc.size = uint32(unsafe.Sizeof(wc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	taskbarCreated, _, _ = pRegisterMessage.Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	hwnd, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(wide(appName))), 0, 0, 0, 0, 0, 0, 0, instance, 0)
	if hwnd == 0 {
		fail("Couldn't create the tray icon.")
		os.Exit(1)
	}
	iconOn, iconOff = makeIcon(true), makeIcon(false)
	tray(nimAdd)

	var m message
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}
