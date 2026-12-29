package main

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func TestGate(t *testing.T) {
	g := newGate(defaults)
	t0 := time.Unix(1000, 0)
	g.reset(t0)
	var got []int
	burstAt := time.Duration(-time.Hour)
	for d := time.Duration(0); d < 180*time.Second; d += 50 * time.Millisecond {
		peak := 0.0
		if d >= burstAt && d < burstAt+8*time.Second {
			peak = 0.02 // our own burst in the meter
		}
		if d >= 50*time.Second && d < 100*time.Second {
			peak = 0.1 // a game
		}
		if g.step(t0.Add(d), peak) {
			burstAt = d
			got = append(got, int(d.Seconds()))
		}
	}
	want := []int{30, 129, 167}
	if len(got) != len(want) {
		t.Fatalf("bursts at %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("bursts at %v, want %v", got, want)
		}
	}
}

func TestChordWAV(t *testing.T) {
	w := chordWAV(2*time.Second, -45, chords[0])
	if len(w) != 44+2*rate*4 || string(w[:4]) != "RIFF" || string(w[36:40]) != "data" ||
		binary.LittleEndian.Uint32(w[4:]) != uint32(len(w)-8) {
		t.Fatal("bad WAV header or length")
	}
	var sq, peak float64
	n := (len(w) - 44) / 2
	for i := range n {
		s := float64(int16(binary.LittleEndian.Uint16(w[44+2*i:]))) / 32767
		sq += s * s
		peak = max(peak, math.Abs(s))
	}
	if db := 10 * math.Log10(sq/float64(n)); math.Abs(db+45) > 0.5 {
		t.Fatalf("level %.1f dBFS", db)
	}
	if g := newGate(defaults); peak >= g.loud {
		t.Fatalf("own burst peak %f would count as other sound", peak)
	}
}

func TestIconResource(t *testing.T) {
	for _, n := range []int{16, 20, 24, 32} {
		if got, want := len(iconResource(drawIcon(n, true))), 40+n*n*4+(n+31)/32*4*n; got != want {
			t.Fatalf("size %d: %d bytes, want %d", n, got, want)
		}
	}
}

func TestSettings(t *testing.T) {
	want := settings{5, 0.5, -55, -80}
	if got := parseSettings(want.String()); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"", "junk", "30 2", "0 2 -60 -70", "30 2 0 -70", "NaN 2 -60 -70"} {
		if got := parseSettings(bad); got != defaults {
			t.Fatalf("%q gave %v", bad, got)
		}
	}
	for _, i := range options[0].values { // every menu combination has to work
		for _, b := range options[1].values {
			for _, d := range options[2].values {
				for _, th := range options[3].values {
					if s := (settings{i, b, d, th}); !s.valid() {
						t.Fatalf("menu allows invalid %v", s)
					}
				}
			}
		}
	}
}
