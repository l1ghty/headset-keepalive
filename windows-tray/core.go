// Headset Keep-Alive: a Windows tray app that plays short, near-inaudible
// noise bursts after a stretch of silence, so a wireless TV headset doesn't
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
	"math/rand"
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

var defaults = settings{interval: 30, burst: 2, db: -60, threshold: -70}

func (s settings) valid() bool {
	return s.burst >= 0.2 && s.interval > s.burst && s.interval <= 600 &&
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
	{"Silence before a burst", "s", []float64{5, 10, 20, 30, 60, 120}, func(s *settings) *float64 { return &s.interval }},
	{"Burst length", "s", []float64{0.5, 1, 2, 4}, func(s *settings) *float64 { return &s.burst }},
	{"Noise volume", "dB", []float64{-70, -65, -60, -55, -50}, func(s *settings) *float64 { return &s.db }},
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
	g.last = now
	g.ownUntil = now.Add(g.burst + time.Second)
	return true
}

// burstWAV returns a stereo 16-bit WAV of pink noise at db dBFS RMS, faded at
// both ends so it never clicks.
func burstWAV(length time.Duration, db float64) []byte {
	n := int(length.Seconds() * rate)
	fade := min(rate/20, n/2)
	pcm := make([]int16, 2*n)
	for ch := range 2 {
		rnd := rand.New(rand.NewSource(int64(ch + 1)))
		x := make([]float64, n)
		var b0, b1, b2, b3, b4, b5, b6, mean, sq float64
		for i := range x { // Paul Kellet's pink noise filter
			w := rnd.Float64()*2 - 1
			b0 = 0.99886*b0 + w*0.0555179
			b1 = 0.99332*b1 + w*0.0750759
			b2 = 0.96900*b2 + w*0.1538520
			b3 = 0.86650*b3 + w*0.3104856
			b4 = 0.55000*b4 + w*0.5329522
			b5 = -0.7616*b5 - w*0.0168980
			x[i] = b0 + b1 + b2 + b3 + b4 + b5 + b6 + w*0.5362
			b6 = w * 0.115926
			mean += x[i] / float64(n)
		}
		for i := range x {
			x[i] -= mean
			sq += x[i] * x[i]
		}
		gain := math.Pow(10, db/20) * 32767 / math.Sqrt(sq/float64(n))
		for i := range x {
			s := x[i] * gain
			if edge := min(i, n-1-i); edge < fade {
				s *= 0.5 - 0.5*math.Cos(math.Pi*float64(edge)/float64(fade))
			}
			pcm[2*i+ch] = int16(math.Round(max(-32768, min(32767, s))))
		}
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
