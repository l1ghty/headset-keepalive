// Headset Keep-Alive: a Windows tray app that plays soft, slow
// chords after a stretch of silence, so a wireless TV headset doesn't
// switch off or re-level its volume.
//
// This file holds the parts that don't need Windows, so they can be tested
// anywhere. main_windows.go has the tray icon and audio.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"time"
)

const rate = 48000

// settings are what the tray menu lets the user change.
type settings struct {
	interval  float64 // seconds without other sound before a burst
	burst     float64 // burst length in seconds
	db        float64 // burst level, dBFS RMS
	threshold float64 // other sound above this level counts, dBFS
}

var defaults = settings{interval: 30, burst: 8, db: -45, threshold: -70}

func (s settings) valid() bool {
	return s.burst >= 0.2 && s.burst <= 60 && s.interval >= 1 && s.interval <= 600 &&
		s.db >= -90 && s.db <= -20 && s.threshold >= -90 && s.threshold <= -20
}

func (s settings) String() string {
	return fmt.Sprintf("%g %g %g %g", s.interval, s.burst, s.db, s.threshold)
}

// parseSettings reads what String wrote; anything unusable gives the defaults.
func parseSettings(text string) settings {
	var s settings
	if _, err := fmt.Sscan(text, &s.interval, &s.burst, &s.db, &s.threshold); err != nil || !s.valid() {
		return defaults
	}
	return s
}

// option is one submenu: a setting and the values it offers.
type option struct {
	title  string
	unit   string
	values []float64
	field  func(*settings) *float64
}

var options = []option{
	{"Silence before the sound", "s", []float64{5, 10, 20, 22, 24, 26, 28, 30, 60, 120}, func(s *settings) *float64 { return &s.interval }},
	{"Sound length", "s", []float64{2, 4, 8, 15}, func(s *settings) *float64 { return &s.burst }},
	{"Volume", "dB", []float64{-80, -75, -70, -65, -60, -55, -50, -45, -40, -35}, func(s *settings) *float64 { return &s.db }},
	{"Other sound counts from", "dB", []float64{-80, -70, -60, -50}, func(s *settings) *float64 { return &s.threshold }},
}

// gate decides when a burst is due.
type gate struct {
	interval, burst time.Duration
	quiet, loud     float64 // peak levels, 0..1
	last            time.Time
	ownUntil        time.Time
}

func newGate(s settings) *gate {
	return &gate{
		interval: seconds(s.interval), burst: seconds(s.burst),
		quiet: math.Pow(10, s.threshold/20),
		// The level meter also shows our own burst, whose peak is about 14 dB
		// over its RMS level. Meanwhile only sound well above that counts.
		loud: math.Pow(10, (s.db+20)/20),
	}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func (g *gate) reset(now time.Time) { g.last, g.ownUntil = now, now }

// step takes the current output peak and reports whether to play a burst now.
func (g *gate) step(now time.Time, peak float64) bool {
	limit := g.quiet
	if now.Before(g.ownUntil) {
		limit = g.loud
	}
	if peak > limit {
		g.last = now
	}
	if now.Sub(g.last) < g.interval {
		return false
	}
	g.last = now.Add(g.burst) // silence counts from its end
	g.ownUntil = now.Add(g.burst + time.Second)
	return true
}

// chords are in Hz, lowest note first; each sound plays the next one.
var chords = [][]float64{
	{130.81, 196.00, 246.94, 293.66, 329.63}, // C major 9
	{110.00, 164.81, 196.00, 246.94, 261.63}, // A minor 9
	{87.31, 130.81, 164.81, 220.00, 261.63},  // F major 7
	{98.00, 146.83, 220.00, 246.94, 329.63},  // G 6/9
}

// swell is a smooth ramp from 0 to 1.
func swell(x float64) float64 {
	return 0.5 - 0.5*math.Cos(math.Pi*max(0, min(1, x)))
}

// chordWAV returns a slow pad chord as a stereo 16-bit WAV at db dBFS RMS. The
// notes drift in one after another and fade out together.
func chordWAV(length time.Duration, db float64, chord []float64) []byte {
	n := int(length.Seconds() * rate)
	mix := make([]float64, 2*n)
	var sq float64
	for i := range n {
		t := float64(i) / float64(n)
		out := swell((1 - t) / 0.45)
		for k, freq := range chord {
			e := swell((t-0.05*float64(k))/0.35) * out / (1 + 0.35*float64(k))
			for ch := range 2 { // slightly detuned left and right, for width
				detune := 1 + float64(2*ch-1)*0.0008*float64(1+k%3)
				p := 2 * math.Pi * freq * detune * float64(i) / rate
				mix[2*i+ch] += e * (math.Sin(p) + 0.15*math.Sin(2*p))
			}
		}
		sq += mix[2*i]*mix[2*i] + mix[2*i+1]*mix[2*i+1]
	}
	gain := math.Pow(10, db/20) * 32767 / math.Sqrt(sq/float64(2*n))
	pcm := make([]int16, 2*n)
	for i, x := range mix {
		pcm[i] = int16(math.Round(max(-32768, min(32767, x*gain))))
	}
	var out bytes.Buffer
	put := func(v any) { binary.Write(&out, binary.LittleEndian, v) }
	size := uint32(len(pcm) * 2)
	out.WriteString("RIFF")
	put(36 + size)
	out.WriteString("WAVEfmt ")
	put(uint32(16))
	put([]uint16{1, 2})
	put([]uint32{rate, rate * 4})
	put([]uint16{4, 16})
	out.WriteString("data")
	put(size)
	put(pcm)
	return out.Bytes()
}

// drawIcon paints headphones: green when on, grey with a slash when off.
func drawIcon(size int, on bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	c := color.NRGBA{0x22, 0xc5, 0x5e, 0}
	if !on {
		c = color.NRGBA{0x96, 0x96, 0x96, 0}
	}
	box := func(x, y, x0, y0, x1, y1, r float64) bool {
		dx := max(x0+r-x, x-(x1-r), 0)
		dy := max(y0+r-y, y-(y1-r), 0)
		return dx*dx+dy*dy <= r*r
	}
	inside := func(x, y float64) bool { // coordinates 0..1
		if !on {
			d := math.Abs(x-y) / math.Sqrt2
			if d < 0.05 && x > 0.06 && x < 0.94 {
				return true
			}
			if d < 0.12 {
				return false
			}
		}
		r := math.Hypot(x-0.5, y-0.5)
		band := y <= 0.55 && r <= 0.44 && r >= 0.33
		return band || box(x, y, 0.06, 0.5, 0.32, 0.92, 0.08) || box(x, y, 0.68, 0.5, 0.94, 0.92, 0.08)
	}
	const ss = 6 // samples per pixel side, for smooth edges
	for py := range size {
		for px := range size {
			hits := 0
			for i := range ss * ss {
				x := (float64(px) + (float64(i%ss)+0.5)/ss) / float64(size)
				y := (float64(py) + (float64(i/ss)+0.5)/ss) / float64(size)
				if inside(x, y) {
					hits++
				}
			}
			c.A = uint8(hits * 255 / (ss * ss))
			img.SetNRGBA(px, py, c)
		}
	}
	return img
}

// iconResource encodes img the way CreateIconFromResourceEx expects: a bitmap
// header of double height, bottom-up BGRA pixels, then an empty 1-bit mask.
func iconResource(img *image.NRGBA) []byte {
	n := img.Bounds().Dx()
	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, []uint32{40, uint32(n), uint32(2 * n), 1 | 32<<16, 0, 0, 0, 0, 0, 0})
	for y := n - 1; y >= 0; y-- {
		for x := range n {
			c := img.NRGBAAt(x, y)
			out.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	out.Write(make([]byte, (n+31)/32*4*n))
	return out.Bytes()
}
