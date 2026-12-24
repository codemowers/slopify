package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/codemowers/slopify/dsp/internal/camilla"
	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

const everything = `
mixers:
  spread:
    channels: { in: 2, out: 4 }
    mapping:
      - { dest: 0, sources: [{ channel: 0 }] }
      - { dest: 1, sources: [{ channel: 0, gain: -6 }, { channel: 1, gain: -6 }] }
      - { dest: 2, sources: [{ channel: 1, inverted: true }] }
      - { dest: 3, sources: [{ channel: 0, gain: 0.25, scale: linear }, { channel: 1, inverted: true, gain: -3 }] }
filters:
  lp: { type: Biquad, parameters: { type: Lowpass, freq: 3000, q: 0.8 } }
  hp: { type: Biquad, parameters: { type: Highpass, freq: 200, q: 0.6 } }
  lp1: { type: Biquad, parameters: { type: LowpassFO, freq: 9000 } }
  hp1: { type: Biquad, parameters: { type: HighpassFO, freq: 100 } }
  peak: { type: Biquad, parameters: { type: Peaking, freq: 500, gain: -7.3, q: 2 } }
  peakbw: { type: Biquad, parameters: { type: Peaking, freq: 700, gain: 5, bandwidth: 0.7 } }
  hs: { type: Biquad, parameters: { type: Highshelf, freq: 4000, gain: -5, slope: 6 } }
  hsq: { type: Biquad, parameters: { type: Highshelf, freq: 4000, gain: 4, q: 0.7 } }
  ls: { type: Biquad, parameters: { type: Lowshelf, freq: 300, gain: 5, slope: 8 } }
  lsq: { type: Biquad, parameters: { type: Lowshelf, freq: 300, gain: -4, q: 0.6 } }
  hs1: { type: Biquad, parameters: { type: HighshelfFO, freq: 2000, gain: 3 } }
  ls1: { type: Biquad, parameters: { type: LowshelfFO, freq: 500, gain: -3 } }
  notch: { type: Biquad, parameters: { type: Notch, freq: 1000, q: 3 } }
  gnotch: { type: Biquad, parameters: { type: GeneralNotch, freq_z: 900, freq_p: 1200, q_p: 1.1, normalize_at_dc: true } }
  bp: { type: Biquad, parameters: { type: Bandpass, freq: 1000, bandwidth: 2 } }
  ap: { type: Biquad, parameters: { type: Allpass, freq: 800, q: 0.9 } }
  ap1: { type: Biquad, parameters: { type: AllpassFO, freq: 800 } }
  lt: { type: Biquad, parameters: { type: LinkwitzTransform, freq_act: 90, q_act: 1.1, freq_target: 50, q_target: 0.7 } }
  free: { type: Biquad, parameters: { type: Free, b0: 0.5, b1: 0.2, b2: 0.1, a1: -0.3, a2: 0.2 } }
  bw5: { type: BiquadCombo, parameters: { type: ButterworthLowpass, freq: 6000, order: 5 } }
  bwh: { type: BiquadCombo, parameters: { type: ButterworthHighpass, freq: 60, order: 3 } }
  lr2: { type: BiquadCombo, parameters: { type: LinkwitzRileyLowpass, freq: 5000, order: 2 } }
  lr4: { type: BiquadCombo, parameters: { type: LinkwitzRileyHighpass, freq: 300, order: 4 } }
  lr6: { type: BiquadCombo, parameters: { type: LinkwitzRileyHighpass, freq: 150, order: 6 } }
  tilt: { type: BiquadCombo, parameters: { type: Tilt, gain: 4 } }
  peq5: { type: BiquadCombo, parameters: { type: FivePointPeq, fls: 80, gls: 3, qls: 0.7, fp1: 200, gp1: -3, qp1: 1, fp2: 800, gp2: 2, qp2: 2, fp3: 3000, gp3: -2, qp3: 1.5, fhs: 9000, ghs: 2, qhs: 0.7 } }
  minus: { type: Gain, parameters: { gain: -2, inverted: true } }
  short: { type: Delay, parameters: { delay: 1, unit: samples } }
  long: { type: Delay, parameters: { delay: 5.3 } }
  far: { type: Delay, parameters: { delay: 123, unit: mm } }
pipeline:
  - { type: Filter, names: [hp, peak, tilt] }
  - { type: Mixer, name: spread }
  - { type: Filter, channels: [0], names: [lp, peakbw, hs, short, ls, notch, minus] }
  - { type: Filter, channels: [1], names: [lp1, hsq, lsq, ap, long, lt, bw5] }
  - { type: Filter, channels: [2], names: [hp1, hs1, ls1, gnotch, ap1, far, lr4] }
  - { type: Filter, channels: [3], names: [free, bwh, lr2, lr6, peq5] }
  - { type: Filter, channels: [1], names: [bp], bypassed: true }
`

func compileString(t *testing.T, src string, opt compileOptions) (*camilla.Program, *compiled) {
	t.Helper()
	return compileAt(t, src, defaultRate, opt)
}

func compileAt(t *testing.T, src string, rate int, opt compileOptions) (*camilla.Program, *compiled) {
	t.Helper()
	b := boards["beocreate"]
	p, err := camilla.Parse([]byte(src), rate, 2)
	if err != nil {
		t.Fatal(err)
	}
	c, err := compile(p, b, opt)
	if err != nil {
		t.Fatal(err)
	}
	return p, c
}

func noise(channels, n int) [][]float64 {
	r := rand.New(rand.NewPCG(1, 2))
	in := make([][]float64, channels)
	for ch := range in {
		for range n {
			in[ch] = append(in[ch], fromFixed(fixed((r.Float64()-0.5)/8)))
		}
	}
	return in
}

// started is a machine whose memory is random except for what the image sets.
func started(t *testing.T, img *image) *machine {
	t.Helper()
	r := rand.New(rand.NewPCG(3, 4))
	m, err := newMachine(img)
	if err != nil {
		t.Fatal(err)
	}
	for i := range m.dm[0] {
		if i >= len(img.dm[0]) || !img.defined[0][i] {
			m.dm[0][i] = int32(r.Uint32())
		}
	}
	return m
}

func process(t *testing.T, m *machine, in [][]float64) [][]float64 {
	t.Helper()
	b := boards["beocreate"]
	out := make([][]float64, len(b.outputs))
	for n := range in[0] {
		for ch, reg := range b.inputs {
			m.io[uint16(reg)] = fixed(in[ch][n])
		}
		if err := m.runFrame(); err != nil {
			t.Fatal(err)
		}
		for ch, reg := range b.outputs {
			out[ch] = append(out[ch], fromFixed(m.io[uint16(reg)]))
		}
	}
	return out
}

// aligned is process without the time that compiled programs look ahead.
func aligned(t *testing.T, m *machine, in [][]float64) [][]float64 {
	t.Helper()
	padded := silence(len(in[0]) + lookahead)
	for ch := range in {
		copy(padded[ch], in[ch])
	}
	out := process(t, m, padded)
	for ch := range out {
		out[ch] = out[ch][lookahead:]
	}
	return out
}

func silence(n int) [][]float64 { return [][]float64{make([]float64, n), make([]float64, n)} }

func TestCompiledMatchesReference(t *testing.T) {
	example, err := os.ReadFile("../../examples/two-way.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"everything": everything, "example": string(example), "empty": "pipeline: []"} {
		_, c := compileString(t, src, compileOptions{})
		roundTrip(t, c.img.program)
		m := started(t, c.img)
		process(t, m, silence(30000)) // the volume reaches 0 dB
		in := noise(2, 4000)
		got, want := aligned(t, m, in), c.program.Run(in, nil)
		for ch := range want {
			worst := 0.0
			for n, v := range want[ch] {
				worst = max(worst, math.Abs(got[ch][n]-v))
			}
			if worst > 3e-6 {
				t.Errorf("%s: channel %d is off by up to %g", name, ch, worst)
			}
			t.Logf("%s: channel %d worst error %.1f LSB", name, ch, worst*(1<<24))
		}
		for ch := len(want); ch < 4; ch++ {
			if slices.ContainsFunc(got[ch], func(v float64) bool { return v != 0 }) {
				t.Errorf("%s: unused output %d is not silent", name, ch)
			}
		}
	}
}

// The coefficients come from the same formulas, so an independent check needs
// CamillaDSP itself.
func TestCamillaDSP(t *testing.T) {
	bin := os.Getenv("SLOPIFY_CAMILLADSP")
	if bin == "" {
		t.Skip("SLOPIFY_CAMILLADSP is not set")
	}
	dir := t.TempDir()
	in := noise(2, 48000)
	var raw bytes.Buffer
	for n := range in[0] {
		binary.Write(&raw, binary.LittleEndian, []float64{in[0][n], in[1][n]})
	}
	if err := os.WriteFile(filepath.Join(dir, "in.raw"), raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf(`devices:
  samplerate: 48000
  chunksize: 1024
  capture: { type: RawFile, channels: 2, filename: %q, format: F64_LE }
  playback: { type: File, channels: 4, filename: %q, format: F64_LE }
`, filepath.Join(dir, "in.raw"), filepath.Join(dir, "out.raw")) + everything
	path := filepath.Join(dir, "conf.yml")
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if msg, err := exec.Command(bin, path).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, msg)
	}
	data, err := os.ReadFile(filepath.Join(dir, "out.raw"))
	if err != nil {
		t.Fatal(err)
	}
	theirs := make([]float64, len(data)/8)
	if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, theirs); err != nil {
		t.Fatal(err)
	}
	if len(theirs) < 4*40000 {
		t.Fatalf("CamillaDSP wrote only %d samples", len(theirs))
	}
	p, c := compileString(t, conf, compileOptions{keepDC: true})
	ours := p.Run(in, nil)
	m := started(t, c.img)
	process(t, m, silence(30000))
	dsp := aligned(t, m, [][]float64{in[0][:8000], in[1][:8000]})
	for ch := range 4 {
		var float, compiled float64
		for n := range min(len(theirs)/4, len(ours[ch])) {
			v := theirs[4*n+ch]
			float = max(float, math.Abs(ours[ch][n]-v))
			if n < 8000 {
				compiled = max(compiled, math.Abs(dsp[ch][n]-v))
			}
		}
		t.Logf("channel %d: reference differs by %.2g, compiled program by %.2g", ch, float, compiled)
		if float > 1e-9 || compiled > 2e-5 {
			t.Errorf("channel %d differs: reference %g, compiled %g", ch, float, compiled)
		}
	}
}

func TestCompiledVolume(t *testing.T) {
	_, c := compileString(t, "pipeline: []", compileOptions{volume: -20, keepDC: true})
	m := started(t, c.img)
	loud := func(n int) [][]float64 {
		in := silence(n)
		for i := range n {
			in[0][i], in[1][i] = 0.5, 0.5
		}
		return in
	}
	last := 0.0
	run := func(n int) float64 {
		for _, v := range process(t, m, loud(n))[0] {
			if math.Abs(v-last) > 0.001 {
				t.Fatalf("volume jumps from %g to %g", last, v)
			}
			last = v
		}
		return last
	}
	near := func(got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("got %g, want %g", got, want)
		}
	}
	last = process(t, m, loud(lookahead+1))[0][lookahead] // the delay fills
	near(run(30000), 0.05)
	set := func(name string, v float64) { m.dm[0][c.controls[name].Address] = fixed(v) }
	set("volume", 1)
	near(run(30000), 0.5)
	set("volume", 100) // limited
	near(run(3000), 0.5)
	set("mute", 1)
	near(run(30000), 0)
	set("volume", -5)
	set("mute", 0)
	near(run(3000), 0)

	_, c = compileString(t, "pipeline: []", compileOptions{muted: true})
	m, last = started(t, c.img), 0
	near(run(3000), 0)
}

func TestCompiledClips(t *testing.T) {
	_, c := compileString(t, "filters: { up: { type: Gain, parameters: { gain: 12 } } }\npipeline: [{ type: Filter, names: [up] }]", compileOptions{keepDC: true})
	m := started(t, c.img)
	process(t, m, silence(30000))
	out := aligned(t, m, [][]float64{{0.9, 0.1}, {-0.9, -0.1}})
	if out[0][0] != fromFixed(1<<24-1) || out[1][0] != -1 {
		t.Errorf("clipped to %v %v", out[0][0], out[1][0])
	}
	if math.Abs(out[0][1]-0.398107) > 1e-5 {
		t.Errorf("got %v", out[0][1])
	}
}

func TestCompileErrors(t *testing.T) {
	filter := func(def string) string {
		return "filters: { f: " + def + " }\npipeline: [{ type: Filter, names: [f] }]"
	}
	for src, want := range map[string]string{
		filter(`{ type: Gain, parameters: { gain: 60 } }`):                                                   "does not fit",
		filter(`{ type: Gain, parameters: { gain: 42 } }`):                                                   "overflow",
		filter(`{ type: Delay, parameters: { delay: 200 } }`):                                                "delay memory",
		"mixers: { m: { channels: { in: 2, out: 11 }, mapping: [] } }\npipeline: [{ type: Mixer, name: m }]": "10 outputs",
	} {
		p, err := camilla.Parse([]byte(src), 48000, 2)
		if err == nil {
			_, err = compile(p, boards["beocreate"], compileOptions{})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s:\n got %v, want %q", src, err, want)
		}
	}
	many := "filters: { f: { type: Biquad, parameters: { type: Peaking, freq: 1000, gain: 0, q: 1 } } }\npipeline: [{ type: Filter, names: [" +
		strings.Repeat("f, ", 150) + "f] }]"
	p, err := camilla.Parse([]byte(many), 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compile(p, boards["beocreate"], compileOptions{}); err == nil || !strings.Contains(err.Error(), "instructions per sample") {
		t.Errorf("got %v", err)
	}
}

func TestCompileFile(t *testing.T) {
	_, _, board := testBoot(t)
	dir := t.TempDir()
	profile, out := filepath.Join(dir, "board.bin"), filepath.Join(dir, "boot.bin")
	if err := os.WriteFile(profile, board, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := compileFile(io.Discard, "../../examples/two-way.yml", "beocreate", profile, out, 0, compileOptions{volume: -20}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := parseBoot(data)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Rate     int
		Controls map[string]control
	}
	text, err := os.ReadFile(filepath.Join(dir, "boot.controls.json"))
	if err != nil || json.Unmarshal(text, &list) != nil {
		t.Fatalf("%v %s", err, text)
	}
	v := list.Controls["volume"]
	if got := fromFixed(int32(img.dm[0][v.Address])); math.Abs(got-0.1) > 1e-6 || list.Rate == 0 {
		t.Errorf("volume in the image is %v, list %+v", got, list)
	}
	// It still runs after the round trip through the image.
	m := started(t, img)
	process(t, m, silence(100))
}

func TestCrossoverSums(t *testing.T) {
	src, err := os.ReadFile("../../examples/two-way.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := camilla.Parse(src, 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	// A Linkwitz-Riley pair adds up to an all-pass.
	for f := 20.0; f < 20000; f *= 1.3 {
		sum := complex128(0)
		for _, step := range []int{2, 3} {
			h := complex128(1)
			for _, one := range p.Steps[step].Filters {
				if one.Biquad != nil {
					h *= one.Biquad.Response(f / 48000)
				}
			}
			sum += h
		}
		if math.Abs(cmplx.Abs(sum)-1) > 1e-6 {
			t.Errorf("%g Hz: %g", f, cmplx.Abs(sum))
		}
	}
}

func TestCompiledMutesWithoutClock(t *testing.T) {
	_, c := compileString(t, "pipeline: []", compileOptions{keepDC: true})
	m := started(t, c.img)
	in := silence(20000)
	for i := range in[0] {
		in[0][i], in[1][i] = 0.5, 0.5
	}
	level := func() float64 { return process(t, m, in)[0][len(in[0])-1] }
	for _, step := range []struct {
		lock int32
		want float64
	}{{1, 0.5}, {0, 0}, {0xff, 0.5}, {0x80, 0}, {0x81, 0.5}} { // 0x80 is S/PDIF
		m.io[asrcLock] = step.lock
		if got := level(); math.Abs(got-step.want) > 1e-6 {
			t.Errorf("ASRC_LOCK %#x: got %g, want %g", step.lock, got, step.want)
		}
	}
}

// Without its clock the sample rate converter holds the last sample.
func TestCompiledBlocksHeldInput(t *testing.T) {
	src, err := os.ReadFile("../../examples/stereo.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"empty": "pipeline: []", "stereo": string(src)} {
		_, c := compileString(t, src, compileOptions{})
		m := started(t, c.img)
		process(t, m, silence(20000))
		held := silence(48000)
		for i := range held[0] {
			held[0][i], held[1][i] = 0.9, -0.9
		}
		for ch, out := range process(t, m, held) {
			if v := math.Abs(out[24000+lookahead]); v > 0.002 {
				t.Errorf("%s: output %d still has %g after half a second", name, ch, v)
			}
			if v := math.Abs(out[len(out)-1]); v > 1e-5 {
				t.Errorf("%s: output %d settles at %g", name, ch, v)
			}
		}
	}
	p := &camilla.Program{Rate: 48000, Inputs: 2}
	if g := cmplx.Abs(blockDC(p).Filters[0].Biquad.Response(20.0 / 48000)); g < 0.995 {
		t.Errorf("the DC blocker leaves %g at 20 Hz", g)
	}
}

// The gate must close on good samples, before what follows a stop is heard.
func TestCompiledStopsSmoothly(t *testing.T) {
	_, c := compileString(t, "pipeline: []", compileOptions{keepDC: true})
	m := started(t, c.img)
	tone := func(from, n int) [][]float64 {
		in := silence(n)
		for i := range n {
			in[0][i] = 0.5 * math.Sin(2*math.Pi*200*float64(from+i)/48000)
			in[1][i] = in[0][i]
		}
		return in
	}
	process(t, m, tone(0, 48000))
	m.io[asrcLock] = 0
	garbage := silence(4800)
	for i := range garbage[0] {
		garbage[0][i], garbage[1][i] = 0.9, -0.9
	}
	out := process(t, m, garbage)
	for i, v := range out[1] {
		if i < lookahead {
			// Never faster than the tone itself plus the closing gate.
			if i > 0 && math.Abs(v-out[1][i-1]) > 0.5*(2*math.Pi*200/48000+gateRamp) {
				t.Fatalf("jumps from %g to %g after %d samples", out[1][i-1], v, i)
			}
		} else if math.Abs(v) > 0.004 {
			t.Fatalf("%g is heard after %d samples", v, i)
		}
	}
}

func TestCompiledKnobs(t *testing.T) {
	const src = `
filters:
  bass: { type: Biquad, parameters: { type: Lowshelf, freq: 100, slope: 6, gain: 3 } }
  treble: { type: Biquad, parameters: { type: Highshelf, freq: 4000, slope: 6, gain: 0 } }
  sub: { type: Gain, parameters: { gain: -2, inverted: true } }
  half: { type: Gain, parameters: { gain: 0.5, scale: linear } }
pipeline:
  - { type: Filter, names: [bass, treble] }
  - { type: Filter, channels: [1], names: [sub, half] }`
	_, c := compileString(t, src, compileOptions{keepDC: true, knobs: []knobRange{{"bass", -10, 10}, {"treble", -10, 10}, {"sub", -20, 0}}})
	m := started(t, c.img)
	check := func(db map[string]int) {
		t.Helper()
		process(t, m, silence(30000))
		in := noise(2, 4000)
		for i := range in[0] { // enough low frequencies to matter
			in[0][i] = in[0][i]/8 + 0.1*math.Sin(2*math.Pi*50*float64(i)/48000)
			in[1][i] /= 8
		}
		want := c.withKnobs(func(k *knob) int { return db[k.Name] }).Run(in, func(float64) {})
		got := aligned(t, m, in)
		for ch := range want {
			for i, w := range want[ch] {
				if math.Abs(got[ch][i]-w) > 2e-6 {
					t.Fatalf("%v: channel %d sample %d is %g, want %g", db, ch, i, got[ch][i], w)
				}
			}
		}
	}
	check(map[string]int{"bass": 3, "sub": -2})
	for _, db := range []map[string]int{{"bass": 10, "treble": 10}, {"bass": -10, "treble": 7, "sub": -20}, {"bass": 1, "treble": -10, "sub": -1}} {
		for _, k := range c.knobs {
			copy(m.dm[0][k.Address:], k.Table[db[k.Name]-k.Min])
		}
		process(t, m, noise(2, 3000)) // turning a knob during sound must not upset it
		check(db)
	}

	p, err := camilla.Parse([]byte(src), 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	for want, k := range map[string]knobRange{
		"no filter": {"other", -10, 10}, "no gain": {"half", -10, 10}, "whole number": {"bass", -10, 2}, "does not fit": {"sub", -10, 50},
	} {
		if _, err := compile(p, boards["beocreate"], compileOptions{knobs: []knobRange{k}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("knob %+v: got %v, want %q", k, err, want)
		}
	}
	for _, v := range []string{"", "=1:2", "bass=3", "bass=5:1", "bass=-10:30", "bass=a:b"} {
		if _, err := parseKnob(v); err == nil {
			t.Errorf("accepted knob %q", v)
		}
	}
}

func TestCompiledLoudness(t *testing.T) {
	for _, attenuate := range []bool{false, true} {
		src := fmt.Sprintf(`
filters:
  loudness: { type: Loudness, parameters: { reference_level: -20, low_boost: 8, high_boost: 5, attenuate_mid: %v } }
  half: { type: Gain, parameters: { gain: -6 } }
pipeline: [{ type: Filter, names: [half, loudness, half] }]`, attenuate)
		_, c := compileString(t, src, compileOptions{keepDC: true, volume: -30})
		k := c.knobs[0]
		if k.Unit != "loudness" || *k.Reference != -20 || len(k.Table) != 41 || k.Initial != 20 {
			t.Fatalf("%+v", k)
		}
		m := started(t, c.img)
		copy(m.dm[0][c.controls["volume"].Address:], []int32{1 << 24}) // to compare more digits
		in := noise(2, 4000)
		for ch := range in {
			for i := range in[ch] {
				in[ch][i] /= 8
			}
		}
		for _, row := range []int{20, 0, 40, 7} {
			copy(m.dm[0][k.Address:], k.Table[row])
			process(t, m, noise(2, 3000))
			process(t, m, silence(30000))
			want := c.withKnobs(func(*knob) int { return row }).Run(in, nil)
			got := aligned(t, m, in)
			for ch := range want {
				for i, w := range want[ch] {
					if math.Abs(got[ch][i]-w) > 2e-6 {
						t.Fatalf("row %d: channel %d sample %d is %g, want %g", row, ch, i, got[ch][i], w)
					}
				}
			}
		}
		// CamillaDSP itself, with its volume 10 dB below the reference: half the boost.
		if bin := os.Getenv("SLOPIFY_CAMILLADSP"); bin != "" {
			dir := t.TempDir()
			var raw bytes.Buffer
			for n := range in[0] {
				binary.Write(&raw, binary.LittleEndian, []float64{in[0][n], in[1][n]})
			}
			conf := fmt.Sprintf("devices:\n  samplerate: 48000\n  chunksize: 1024\n"+
				"  capture: { type: RawFile, channels: 2, filename: %q, format: F64_LE }\n"+
				"  playback: { type: File, channels: 2, filename: %q, format: F64_LE }\n", filepath.Join(dir, "in"), filepath.Join(dir, "out")) + src
			if err := errors.Join(os.WriteFile(filepath.Join(dir, "in"), raw.Bytes(), 0o600), os.WriteFile(filepath.Join(dir, "conf.yml"), []byte(conf), 0o600)); err != nil {
				t.Fatal(err)
			}
			if msg, err := exec.Command(bin, "--gain=-30", filepath.Join(dir, "conf.yml")).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, msg)
			}
			data, err := os.ReadFile(filepath.Join(dir, "out"))
			if err != nil || len(data) < 16*3000 {
				t.Fatalf("CamillaDSP wrote %d bytes: %v", len(data), err)
			}
			theirs := make([]float64, len(data)/8)
			if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, theirs); err != nil {
				t.Fatal(err)
			}
			ours := c.withKnobs(func(*knob) int { return 20 }).Run(in, nil)
			worst, volume := 0.0, math.Pow(10, -30.0/20)
			for n := range min(len(theirs)/2, len(in[0])) {
				for ch := range 2 {
					worst = max(worst, math.Abs(ours[ch][n]*volume-theirs[2*n+ch]))
				}
			}
			t.Logf("attenuate_mid %v: at most %.2g from CamillaDSP", attenuate, worst)
			if worst > 1e-6 {
				t.Errorf("differs from CamillaDSP by %g", worst)
			}
		}
	}
	if _, err := compile(mustParse(t, "filters: { l: { type: Loudness, parameters: { reference_level: -20 } } }\npipeline: [{ type: Filter, names: [l] }]"),
		boards["beocreate"], compileOptions{knobs: []knobRange{{"l", -10, 10}}}); err == nil || !strings.Contains(err.Error(), "without asking") {
		t.Errorf("got %v", err)
	}
}

func TestCompiledOutputLevels(t *testing.T) {
	src := "mixers: { m: { channels: { in: 2, out: 4 }, mapping: [{ dest: 0, sources: [{ channel: 0 }] }, { dest: 1, sources: [{ channel: 1 }] }, { dest: 2, sources: [{ channel: 0 }] }, { dest: 3, sources: [{ channel: 1 }] }] } }\npipeline: [{ type: Mixer, name: m }]"
	_, c := compileString(t, src, compileOptions{keepDC: true, volume: -20, levels: true})
	if len(c.knobs) != 2 || c.knobs[0].Name != "speaker_AB" || c.knobs[1].Name != "speaker_CD" {
		t.Fatalf("%d levels", len(c.knobs))
	}
	m := started(t, c.img)
	copy(m.dm[0][c.controls["volume"].Address:], []int32{fixed(0.1)})
	for _, db := range [][2]int{{0, 0}, {12, -12}, {-3, 7}} {
		for i, k := range c.knobs {
			copy(m.dm[0][k.Address:], k.Table[db[i]-k.Min])
		}
		process(t, m, silence(30000))
		in := noise(2, 2000)
		got := aligned(t, m, in)
		for ch := range got[:4] {
			gain := 0.1 * math.Pow(10, float64(db[ch/2])/20)
			for i, v := range got[ch] {
				if math.Abs(v-gain*in[ch%2][i]) > 1e-6 {
					t.Fatalf("%v: output %d sample %d is %g, want %g", db, ch, i, v, gain*in[ch%2][i])
				}
			}
		}
	}
}

func TestCompiledBalance(t *testing.T) {
	_, c := compileString(t, "pipeline: []", compileOptions{keepDC: true, balance: true})
	k := c.knobs[0]
	m := started(t, c.img)
	for db, want := range map[int][2]float64{0: {1, 1}, 6: {math.Pow(10, -0.3), 1}, -12: {1, math.Pow(10, -0.6)}} {
		copy(m.dm[0][k.Address:], k.Table[db-k.Min])
		process(t, m, silence(30000))
		in := noise(2, 2000)
		got := aligned(t, m, in)
		for ch, gain := range want {
			for i, v := range in[ch] {
				if math.Abs(got[ch][i]-gain*v) > 1e-6 {
					t.Fatalf("%d dB: output %d sample %d is %g, want %g", db, ch, i, got[ch][i], gain*v)
				}
			}
		}
	}
}

func TestCompiledCrossover(t *testing.T) {
	src, err := os.ReadFile("../../examples/stereo-bass.yml")
	if err != nil {
		t.Fatal(err)
	}
	cross, err := parseCrossover("bass_only,no_bass=40:200")
	if err != nil {
		t.Fatal(err)
	}
	for _, rate := range []int{48000, 96000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			t.Parallel()
			_, c := compileAt(t, string(src), rate, compileOptions{keepDC: true, cross: cross})
			k := c.knob("no_bass")
			if len(k.Choices) != 34 || k.Choices[0] != "Off" || k.Choices[k.Initial] != "60 Hz" || k.Choices[33] != "200 Hz" || len(k.Table) != 34 {
				t.Fatalf("%v, starts at %d", k.Choices, k.Initial)
			}
			m := started(t, c.img)
			tone := func(from, n int, hz ...float64) [][]float64 {
				in := silence(n)
				for i := range n {
					for _, f := range hz {
						in[0][i] += 0.25 * math.Sin(2*math.Pi*f*float64(from+i)/float64(rate))
					}
					in[1][i] = in[0][i]
				}
				return in
			}
			peak := func(v []float64) (p float64) {
				for _, x := range v {
					p = max(p, math.Abs(x))
				}
				return p
			}
			late := lookahead * pace(rate)
			process(t, m, silence(30000*pace(rate)))
			for _, row := range []int{k.Initial, 0, 1, 33} {
				copy(m.dm[0][k.Address:], k.Table[row])
				process(t, m, silence(30000*pace(rate)))
				in := tone(0, rate/4+late, 47, 441)
				got := process(t, m, in)
				want := c.withKnobs(func(o *knob) int {
					if o == k {
						return row
					}
					return o.Initial
				}).Run(in, nil)
				for ch := range want {
					for i := range want[ch][:rate/4] {
						if math.Abs(got[ch][late+i]-want[ch][i]) > 2e-6 {
							t.Fatalf("%s: output %d sample %d is %g, want %g", k.Choices[row], ch, i, got[ch][late+i], want[ch][i])
						}
					}
				}
			}
			// Each speaker gets its share: 6 dB less at the crossover, little beyond it.
			for _, f := range []struct{ hz, low, high float64 }{{200, 0.5, 0.5}, {50, 1, 0.004}, {800, 0.004, 1}} {
				p := c.withKnobs(func(o *knob) int { return o.Min + len(o.Table) - 1 })
				gain := func(name string) float64 {
					h := complex128(1)
					for _, s := range p.Steps {
						for _, one := range s.Filters {
							if one.Name == name {
								h *= one.Biquad.Response(f.hz / float64(rate))
							}
						}
					}
					return cmplx.Abs(h)
				}
				if l, h := gain("bass_only"), gain("no_bass"); math.Abs(l-f.low) > 0.005 || math.Abs(h-f.high) > 0.005 {
					t.Errorf("at %g Hz: %.4f to the bass, %.4f to the rest", f.hz, l, h)
				}
			}
			// Turning it during music must not ring or jump.
			at := 0
			play := func(n int) [][]float64 {
				out := process(t, m, tone(at, n, 47, 441))
				at += n
				return out
			}
			play(rate)
			for _, row := range []int{0, 1, 33, 0, 33, 1, 0, 5} {
				copy(m.dm[0][k.Address:], k.Table[row])
				out := play(rate / 2)
				for ch := range 4 {
					if p := peak(out[ch]); p > 0.62 { // the tones alone reach 0.5
						t.Errorf("output %d reaches %.3f on the way to %s", ch, p, k.Choices[row])
					}
				}
			}
		})
	}
	for want, x := range map[string]*crossover{"no filter": {[]string{"other"}, 40, 80}, "in steps": {[]string{"no_bass"}, 65, 80}, "another knob": {[]string{"bass"}, 90, 110}} {
		if _, err := compile(mustParse(t, string(src)), boards["beocreate"], compileOptions{knobs: []knobRange{{"bass", -10, 10}}, cross: x}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: got %v, want %q", x, err, want)
		}
	}
	for _, v := range []string{"", "a", "a=40", "a,=40:80", "a=80:40", "a=40:82", "a=1:80"} {
		if _, err := parseCrossover(v); err == nil {
			t.Errorf("accepted crossover %q", v)
		}
	}
}

func mustParse(t *testing.T, src string) *camilla.Program {
	t.Helper()
	p, err := camilla.Parse([]byte(src), 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCompiledOutputDelays(t *testing.T) {
	const both = `
filters:
  low: { type: BiquadCombo, parameters: { type: LinkwitzRileyLowpass, freq: 2500, order: 4 } }
  align: { type: Delay, parameters: { delay: 5, unit: ms } }
  bass: { type: Biquad, parameters: { type: Lowshelf, freq: 100, slope: 6, gain: 0 } }
mixers:
  out:
    channels: { in: 2, out: 10 }
    mapping:
      - { dest: 0, sources: [{ channel: 0 }] }
      - { dest: 1, sources: [{ channel: 1 }] }
      - { dest: 3, sources: [{ channel: 0, gain: -6 }, { channel: 1, gain: -6 }] }
      - { dest: 4, sources: [{ channel: 0 }] }
      - { dest: 5, sources: [{ channel: 1, inverted: true }] }
      - { dest: 8, sources: [{ channel: 1 }] }
pipeline:
  - { type: Filter, names: [bass] }
  - { type: Mixer, name: out }
  - { type: Filter, channels: [0, 3], names: [low, align] }`
	for _, tt := range []struct {
		src            string
		memory, atMost int // ms
		pairs          int
	}{{both, 0, 170, 4}, {both, dataWords, 427, 4}, {"pipeline: []", 0, 170, 1}} {
		_, c := compileString(t, tt.src, compileOptions{keepDC: true, delays: true, memory: tt.memory})
		most := (len(c.delays[0].Table) - 1) / 10 // ms
		if len(c.delays) != tt.pairs || most > tt.atMost || most < tt.atMost*7/10 {
			t.Fatalf("%d delays of up to %d ms", len(c.delays), most)
		}
		if left := c.memory - max(c.used[0], c.used[1]); left > 48 {
			t.Errorf("%d words of memory are not used", left)
		}
		m := started(t, c.img)
		m.words = c.memory
		for round := range 3 {
			by := make([]int, 5) // samples by output pair
			for i, k := range c.delays {
				row := []int{0, most, 7 * i}[(round+i)%3]
				if round == 0 {
					row = 0
				}
				m.dm[0][k.Address] = k.Table[10*row][0]
				by[slices.Index(boards["beocreate"].pairs, k.Name)] = 48 * row
			}
			process(t, m, noise(2, 1000))
			process(t, m, silence(30000))
			in := noise(2, 3000)
			want := c.program.Run(in, func(float64) {})
			padded := silence(len(in[0]) + lookahead + 48*most)
			for ch := range in {
				copy(padded[ch], in[ch])
			}
			got := process(t, m, padded)
			for ch := range want {
				for i, w := range want[ch] {
					if g := got[ch][lookahead+by[ch/2]+i]; math.Abs(g-w) > 1e-6 {
						t.Fatalf("round %d: output %d sample %d is %g, want %g", round, ch, i, g, w)
					}
				}
			}
		}
	}
	// Changing a delay fades instead of jumping.
	_, c := compileString(t, both, compileOptions{delays: true})
	m := started(t, c.img)
	tone := silence(20000)
	for i := range tone[0] {
		tone[0][i] = 0.1 * math.Sin(2*math.Pi*100*float64(i)/48000)
	}
	process(t, m, tone)
	m.dm[0][c.delays[2].Address] = c.delays[2].Table[330][0]
	out := process(t, m, tone)[4]
	quiet := 1.0
	for i := 1; i < 2000; i++ {
		if step := math.Abs(out[i] - out[i-1]); step > 0.003 {
			t.Fatalf("a step of %g at sample %d", step, i)
		}
		if i > 200 && i < 300 {
			quiet = min(quiet, math.Abs(out[i])+math.Abs(out[i+1]))
		}
	}
	if quiet > 1e-3 {
		t.Errorf("did not go silent in between: %g", quiet)
	}
}

// Whatever goes wrong before the volume, it still applies.
func TestCompiledVolumeIsLast(t *testing.T) {
	_, c := compileString(t, "pipeline: []", compileOptions{volume: -40, delays: true})
	m := started(t, c.img)
	process(t, m, silence(20000))
	for ch, reg := range boards["beocreate"].outputs[:2] {
		body := c.source[strings.Index(c.source, "; Outputs"):]
		at, err := strconv.ParseInt(regexp.MustCompile(`ld\.a r0x61, \[(0x[0-9a-f]+)\]`).FindAllStringSubmatch(body, -1)[ch][1], 0, 32)
		if err != nil {
			t.Fatal(err)
		}
		// Replace the signal between the program's last write and the outputs.
		start := 0
		for pc := range m.prog {
			if in := decode(m.prog[pc:]); in.text == fmt.Sprintf("ld.a r0x61, [0x%04x]", at) {
				start = pc
			}
		}
		m.dm[0][at] = 100 << 24
		m.steps = 0
		for pc := start; m.io[uint16(reg)] == 0; {
			if pc, err = m.step(pc); err != nil || pc < 0 {
				t.Fatalf("no output: %v", err)
			}
		}
		if got := fromFixed(m.io[uint16(reg)]); math.Abs(got-0.04) > 1e-4 {
			t.Errorf("output %d is %g after a fault, at volume 0.01", ch, got)
		}
	}
}

// Everything above holds at the other rates, including the times.
func TestCompiledRates(t *testing.T) {
	src, err := os.ReadFile("../../examples/stereo.yml")
	if err != nil {
		t.Fatal(err)
	}
	// Two low filters that 8.24 coefficients would distort or make unstable.
	low := "filters: { f: { type: Biquad, parameters: { type: Highpass, freq: 15, q: 0.7 } }, g: { type: Biquad, parameters: { type: Lowpass, freq: 4, q: 0.7 } } }\n" +
		"pipeline: [{ type: Filter, channels: [0], names: [f] }, { type: Filter, channels: [1], names: [g] }]"
	for _, rate := range []int{48000, 96000, 192000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			t.Parallel()
			for name, src := range map[string]string{"stereo": string(src), "low": low} {
				want, c := compileAt(t, src, rate, compileOptions{keepDC: true})
				roundTrip(t, c.img.program)
				m := started(t, c.img)
				for _, k := range c.knobs { // the full loudness boost, whose short coefficients are a bit off
					full := len(k.Table) - 1
					copy(m.dm[0][k.Address:], k.Table[full])
					for n, f := range want.Steps[0].Filters[2:4] {
						if e, at := roundingError(*f.Biquad, *k.filters[full][n].Biquad, float64(rate)); e > 0.2 {
							t.Errorf("rounding changes %s by %.2f dB at %.0f Hz", k.Name, e, at)
						}
					}
					want = c.withKnobs(func(*knob) int { return full })
				}
				process(t, m, silence(30000*pace(rate)))
				in := silence(rate / 4)
				for i, v := range noise(2, len(in[0])) {
					copy(in[i], v)
					for n := range in[i] {
						in[i][n] = in[i][n]/2 + 0.2 // much of it at low frequencies
					}
				}
				late := lookahead * pace(rate)
				padded := silence(len(in[0]) + late)
				copy(padded[0], in[0])
				copy(padded[1], in[1])
				got, ref := process(t, m, padded), want.Run(in, nil)
				worst := 0.0
				for ch := range ref {
					for n, v := range ref[ch] {
						worst = max(worst, math.Abs(got[ch][late+n]-v))
					}
				}
				t.Logf("%s at %d Hz: %d of %d instructions, worst error %.2g", name, rate, c.steps, c.limit, worst)
				// At 48 kHz one filter is close enough to keep its short coefficients.
				if worst > 1e-6 && rate > 48000 || worst > 1e-3 {
					t.Errorf("%s differs from the exact filters by %g", name, worst)
				}
			}
		})
	}
}

func TestCompileRateSettings(t *testing.T) {
	_, _, profile := testBoot(t)
	dir := t.TempDir()
	board := filepath.Join(dir, "board.bin")
	if err := os.WriteFile(board, profile, 0o600); err != nil {
		t.Fatal(err)
	}
	for rate, want := range map[int][3]uint16{48000: {2, 2, 1}, 96000: {3, 3, 1}, 192000: {4, 4, 0}} {
		for _, from := range []string{"", board} {
			out := filepath.Join(dir, "boot.bin")
			if err := compileFile(io.Discard, "../../examples/stereo.yml", "beocreate", from, out, rate, compileOptions{delays: true}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			_, set, err := parseBoot(data)
			if err != nil {
				t.Fatal(err)
			}
			if from != "" && rate == 48000 {
				continue // the profile's own settings
			}
			for i, addr := range []int{selfboot.StartPulse, 0xf219, 0xf690} {
				if got, ok := set.Register(addr); !ok || got != want[i] {
					t.Errorf("%d Hz, profile %q: register 0x%04x is %d, want %d", rate, from, addr, got, want[i])
				}
			}
		}
	}
	if err := compileFile(io.Discard, "../../examples/stereo.yml", "beocreate", "", "", 44100, compileOptions{}); err == nil {
		t.Error("44100 Hz is not refused")
	}
}
