import QtQuick
import Quickshell
import Quickshell.Io

// Owns the one keepalive.py process and its settings. The bar has a widget per
// monitor, so both live here rather than in the widget.
Item {
  id: root

  property var shell: null

  readonly property string script: Quickshell.env("HOME") + "/Documents/headset-keepalive/keepalive.py"
  property string settingsPath: Quickshell.env("HOME") + "/.config/headset-keepalive.json"

  // What the settings card offers.
  readonly property var choices: ({
    interval: [5, 10, 20, 30, 60, 120],
    burst: [0.5, 1, 2, 4],
    db: [-70, -65, -60, -55, -50],
    threshold: [-80, -70, -60, -50]
  })
  readonly property var defaults: ({ interval: 30, burst: 2, db: -60, threshold: -70 })
  property var settings: defaults

  // On whenever the shell starts.
  property bool on: true
  // The script quit by itself; it is retried while `on`.
  property bool failed: false

  property bool loaded: false
  property bool stopping: false

  function toggle() {
    failed = false
    on = !on
  }

  function clean(data) {
    function pick(key, low, high) {
      var value = data ? data[key] : undefined
      return typeof value === "number" && value >= low && value <= high ? value : root.defaults[key]
    }
    var next = { interval: pick("interval", 1, 600), burst: pick("burst", 0.2, 60),
                 db: pick("db", -90, -20), threshold: pick("threshold", -90, -20) }
    return next.burst < next.interval ? next : root.defaults
  }

  function apply(data) {
    var next = clean(data)
    var changed = JSON.stringify(next) !== JSON.stringify(settings)
    if (changed) settings = next
    if (!loaded) loaded = true
    if (changed && player.running) stop() // sync() starts it again
    else sync()
    return changed
  }

  function change(key, value) {
    var next = Object.assign({}, settings)
    next[key] = value
    save(next)
  }

  function reset() { save(defaults) }

  function save(next) {
    if (apply(next)) file.setText(JSON.stringify(settings, null, 2) + "\n")
  }

  function stop() {
    if (stopping) return
    stopping = true
    player.running = false
  }

  function sync() {
    retry.stop()
    if (stopping || !loaded) return // onExited comes back here
    if (on) player.running = true
    else if (player.running) stop()
  }

  onOnChanged: sync()

  FileView {
    id: file
    path: root.settingsPath
    watchChanges: true
    atomicWrites: true
    printErrors: false
    onFileChanged: reload()
    onLoaded: {
      var data = null
      try { data = JSON.parse(text()) } catch (e) { console.warn("headset-keepalive: unreadable settings, using defaults") }
      root.apply(data)
    }
    onLoadFailed: if (!root.loaded) root.apply(null)
  }

  Process {
    id: player
    // setpriv stops the script if the shell dies without cleaning up.
    command: ["setpriv", "--pdeathsig", "TERM", "/usr/bin/python3", root.script,
              "--interval", String(root.settings.interval), "--burst", String(root.settings.burst),
              "--db", String(root.settings.db), "--threshold", String(root.settings.threshold)]
    onStarted: healthy.restart()
    onExited: function(exitCode, exitStatus) {
      healthy.stop()
      if (root.stopping) {
        root.stopping = false
        Qt.callLater(root.sync)
        return
      }
      if (!root.on) return
      console.warn("headset-keepalive: script exited with code " + exitCode)
      root.failed = true
      retry.restart()
    }
  }

  // omarchy-shell l1ght.headset-keepalive toggle
  IpcHandler {
    target: "l1ght.headset-keepalive"
    function toggle(): string { root.toggle(); return root.on ? "on" : "off" }
    function status(): string { return !root.on ? "off" : root.failed ? "failed" : "on" }
  }

  // Still running after a moment: a failure before it is over.
  Timer { id: healthy; interval: 2000; onTriggered: root.failed = false }
  Timer { id: retry; interval: 10000; onTriggered: root.sync() }
}
