package camilla

import (
	"math"
	"math/cmplx"
	"strings"
	"testing"
)

func one(def string) string {
	return "filters: { f: " + def + " }\npipeline: [{ type: Filter, names: [f] }]"
}

func TestErrors(t *testing.T) {
	mixer := func(def string) string {
		return "mixers: { m: " + def + " }\npipeline: [{ type: Mixer, name: m }]"
	}
	for src, want := range map[string]string{
		"pipelin: []": "not found",
		"filters: { f: { type: Gain }, f: { type: Gain } }":                                                  "already set",
		one(`{ type: Conv, parameters: { type: Raw } }`):                                                     `"Conv" is not supported`,
		one(`{ type: Volume, parameters: { fader: Aux1 } }`):                                                 `"Volume" is not supported`,
		one(`{ type: Loudness }`):                                                                            "reference_level is missing",
		one(`{ type: Loudness, parameters: { reference_level: -20, fader: Aux1 } }`):                         "only Main",
		one(`{ type: Loudness, parameters: { reference_level: -20, low_boost: 21 } }`):                       "from 0 to 20",
		one(`{ type: Gain }`):                                                                                "gain is missing",
		one(`{ type: Gain, parameters: { gain: .nan } }`):                                                    "must be a number",
		one(`{ type: Gain, parameters: { gain: 1, gian: 2 } }`):                                              "gian is not supported",
		one(`{ type: Gain, parameters: { gain: 11, scale: linear } }`):                                       "outside",
		one(`{ type: Biquad, parameters: { type: Lowpass, freq: 24000, q: 1 } }`):                            "half the sample rate",
		one(`{ type: Biquad, parameters: { type: Lowpass, freq: 100 } }`):                                    "q is missing",
		one(`{ type: Biquad, parameters: { type: Bessel, freq: 100 } }`):                                     `"Bessel" is not supported`,
		one(`{ type: Biquad, parameters: { type: Notch, freq: 9, q: 1, bandwidth: 1 } }`):                    "not both",
		one(`{ type: Biquad, parameters: { type: Free, b0: 1, b1: 0, b2: 0, a1: 0, a2: 1 } }`):               "unstable",
		one(`{ type: BiquadCombo, parameters: { type: LinkwitzRileyLowpass, freq: 100, order: 3 } }`):        "even",
		one(`{ type: BiquadCombo, parameters: { type: ButterworthLowpass, freq: 100, order: 2.5 } }`):        "whole number",
		one(`{ type: Delay, parameters: { delay: 1, subsample: true } }`):                                    "subsample",
		one(`{ type: Delay, parameters: { delay: -1 } }`):                                                    "negative",
		"pipeline: [{ type: Processor, name: x }]":                                                           `"Processor" is not supported`,
		"pipeline: [{ type: Filter, names: [x] }]":                                                           `no filter "x"`,
		"pipeline: [{ type: Filter, channels: [2], names: [] }]":                                             "channel 2 does not exist",
		"pipeline: [{ type: Filter, channels: [1, 1], names: [] }]":                                          "listed twice",
		"pipeline: [{ type: Mixer, name: x }]":                                                               `no mixer "x"`,
		mixer(`{ channels: { in: 3, out: 2 }, mapping: [] }`):                                                "expects 3 channels",
		mixer(`{ channels: { in: 2, out: 1 }, mapping: [{ dest: 1, sources: [] }] }`):                        "output 1",
		mixer(`{ channels: { in: 2, out: 1 }, mapping: [{ dest: 0, sources: [{ channel: 2 }] }] }`):          "source 2",
		"devices: { capture: { channels: 6 } }":                                                              "capture has 6",
		"devices: { playback: { channels: 6 } }":                                                             "playback has 6",
		"devices: { samplerate: 44100 }\n" + one(`{ type: Delay, parameters: { delay: 1, unit: samples } }`): "sample rate it was written for",
	} {
		if _, err := Parse([]byte(src), 48000, 2); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s:\n got %v, want %q", src, err, want)
		}
	}
}

func TestOptionalValues(t *testing.T) {
	src := `
title: x
description: y
devices: { samplerate: 44100, chunksize: 1024, capture: { type: Alsa, channels: 2, device: "hw:0" } }
filters:
  peq_48000_2: { type: Gain, description: text, parameters: { gain: -6, scale: null, inverted: null, mute: true } }
  unused: { type: Conv, parameters: { type: Raw, filename: x } }
processors: { c: { type: Compressor } }
pipeline:
  - { type: Filter, description: text, channels: null, names: ["peq_$samplerate$_$channels$"] }
  - { type: Processor, name: c, bypassed: true }
`
	p, err := Parse([]byte(src), 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 1 || len(p.Steps[0].Channels) != 2 || *p.Steps[0].Filters[0].Gain != 0 {
		t.Errorf("%+v", p)
	}
}

func TestResponses(t *testing.T) {
	for _, c := range []struct {
		def   string
		freq  float64
		level float64
	}{
		{`{ type: Biquad, parameters: { type: Peaking, freq: 1000, gain: -7, q: 2 } }`, 1000, -7},
		{`{ type: Biquad, parameters: { type: Lowshelf, freq: 1000, gain: 6, q: 0.7 } }`, 1, 6},
		{`{ type: Biquad, parameters: { type: Highshelf, freq: 1000, gain: 6, slope: 6 } }`, 1, 0},
		{`{ type: Biquad, parameters: { type: HighshelfFO, freq: 1000, gain: 6 } }`, 23999, 6},
		{`{ type: BiquadCombo, parameters: { type: LinkwitzRileyHighpass, freq: 1000, order: 8 } }`, 1000, -6.0206},
		{`{ type: BiquadCombo, parameters: { type: ButterworthLowpass, freq: 1000, order: 7 } }`, 1000, -3.0103},
	} {
		p, err := Parse([]byte(one(c.def)), 48000, 2)
		if err != nil {
			t.Fatal(err)
		}
		h := complex128(1)
		for _, f := range p.Steps[0].Filters {
			h *= f.Biquad.Response(c.freq / 48000)
		}
		if got := 20 * math.Log10(cmplx.Abs(h)); math.Abs(got-c.level) > 0.01 {
			t.Errorf("%s: %.3f dB at %g Hz, want %g", c.def, got, c.freq, c.level)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(one(`{ type: Biquad, parameters: { type: Peaking, freq: 1000, gain: -7, q: 2 } }`)))
	f.Fuzz(func(t *testing.T, src []byte) {
		if p, err := Parse(src, 48000, 2); err == nil && (p.Outputs < 1 || p.Outputs > 64) {
			t.Fatalf("%d outputs", p.Outputs)
		}
	})
}
