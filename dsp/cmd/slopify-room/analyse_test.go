package main

import (
	"math"
	"math/rand/v2"
	"strings"
	"testing"
)

type path struct{ ms, gain float64 }

// room records the sweeps at a microphone whose clock runs fast by drift, with an
// echo of every speaker and some noise.
func room(paths []path, latency, drift, noise float64) []float64 {
	s := sweep(sweepSeconds)
	r := rand.New(rand.NewPCG(1, 2))
	out := make([]float64, leadIn+(len(paths)+1)*slot+rate)
	at := func(t float64) float64 {
		i := int(math.Floor(t))
		if i < 0 || i+1 >= len(s) {
			return 0
		}
		f := t - float64(i)
		return s[i]*(1-f) + s[i+1]*f
	}
	for n := range out {
		t := float64(n) / (1 + drift) // in the sound card's samples
		for i := range len(paths) + 1 {
			p := paths[i%len(paths)]
			start := float64(leadIn+i*slot) + (latency+p.ms)*rate/1000
			if t > start-2 && t < start+slot {
				out[n] += p.gain * (at(t-start) + 0.4*at(t-start-0.0071*rate))
			}
		}
		out[n] += noise * r.NormFloat64()
	}
	return out
}

func TestAnalyse(t *testing.T) {
	db := func(v float64) float64 { return math.Pow(10, v/20) }
	paths := []path{{8.0, 0.02}, {8.3, 0.02}, {5.1, -0.02 * db(4)}, {5.2, 0.02 * db(4)}}
	got, err := analyse(room(paths, 60, 150e-6, 1e-4), []string{"Speaker AB", "Speaker CD"}, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		s := got.Speakers[i]
		if math.Abs(s.Delay-(p.ms-5.1)) > 0.03 {
			t.Errorf("speaker %d: %.2f ms after the first, want %.2f", i, s.Delay, p.ms-5.1)
		}
		if want := 20*math.Log10(math.Abs(p.gain)/0.02) - 4; math.Abs(s.Level-want) > 0.3 {
			t.Errorf("speaker %d: %.1f dB, want %.1f", i, s.Level, want)
		}
	}
	if len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "Speaker CD left") {
		t.Errorf("notes: %q", got.Notes)
	}
	if a, b := got.Settings[0], got.Settings[1]; a.Delay != 0 || a.Level != 0 || b.Delay != 30 || b.Level != -4 {
		t.Errorf("settings %+v", got.Settings)
	}
}

func TestAnalyseRefuses(t *testing.T) {
	quiet := func(int, int) {}
	for want, r := range map[string][]float64{
		"[Speaker CD left Speaker CD right]": room([]path{{8, 0.02}, {8, 0.02}, {5, 0}, {5, 0}}, 60, 0, 1e-4),
		"too short":                          make([]float64, 5*rate),
	} {
		if _, err := analyse(r, []string{"Speaker AB", "Speaker CD"}, quiet); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}
