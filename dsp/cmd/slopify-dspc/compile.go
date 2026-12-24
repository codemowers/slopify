package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/codemowers/slopify/dsp/internal/camilla"
	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

// The compiler turns a camilla.Program into assembly. It only uses instruction
// forms that are common in published programs, at fixed addresses: signals are
// 64 bits wide in DM0, delay lines 32 bits in a circular buffer in each bank.

type board struct {
	chip            string
	inputs, outputs []uint32
	lock            uint32 // the inputs' bit in ASRC_LOCK
	labels          []string
	pairs           []string // names of the outputs' delays, two outputs each
	converters      []int    // registers with the output rate of a sample rate converter
	ports           []int    // registers with the rate of an output port
	spdif           int      // register that enables the S/PDIF output
}

const (
	defaultRate  = 48000
	maxSPDIFRate = 96000 // of the output, from the data sheet
)

// settings are the registers that depend on the sample rate. They are written at
// every rate, because a DSP that is loaded again keeps those of the last program.
func (b board) settings(rate int) ([]selfboot.Block, error) {
	var out []selfboot.Block
	set := func(addr int, v uint32) {
		out = append(out, selfboot.Block{Addr: addr, Words: []uint32{v}})
	}
	for pulse, hz := range pulseRate {
		if hz != rate {
			continue
		}
		for _, addr := range b.converters {
			set(addr, 5) // the rate of the core
		}
		for _, addr := range b.ports {
			set(addr, uint32(pulse)) // same numbers as START_PULSE, from clock generator 1
		}
		on := uint32(1)
		if rate > maxSPDIFRate {
			on = 0
		}
		set(b.spdif, on)
		set(selfboot.StartPulse, uint32(pulse))
		return out, nil
	}
	return nil, fmt.Errorf("sample rate %d: use 48000, 96000 or 192000", rate)
}

var boards = map[string]board{
	// Raspberry Pi through sample rate converter 0; converter 7 (0xfc3e, 0xfc3f) is
	// S/PDIF. Universal v11 applies volumeLimitPiRegister to the first pair and
	// volumeLimitSPDIFRegister to the second. Outputs are in the order of its A-D controls.
	"beocreate": {"adau1451", []uint32{0xfc30, 0xfc31},
		[]uint32{0xfcd1, 0xfcd0, 0xfcc0, 0xfcc1, 0xfcf0, 0xfcf1, 0xfce0, 0xfce1, 0xfce8, 0xfce9}, 1 << 0,
		[]string{"A", "B", "C", "D", "S/PDIF left", "S/PDIF right", "I2S OUT2 left", "I2S OUT2 right", "I2S OUT3 left", "I2S OUT3 right"},
		[]string{"speaker_AB_delay", "speaker_CD_delay", "SPDIF_delay", "I2S2_delay", "I2S3_delay"},
		[]int{0xf140, 0xf147}, []int{0xf211, 0xf215, 0xf219, 0xf21d}, 0xf690},
}

const (
	coreClock   = 294912000
	asrcLock    = 0xf580     // one bit per sample rate converter with a clock
	firstData   = 0x10       // published programs leave the words below alone or clear them
	volumeRamp  = 1.0 / 1024 // this and the next three are for 48 kHz, see pace
	gateRamp    = 1.0 / 128
	delayFade   = 1.0 / 256
	outputLimit = 4    // before the volume, 12 dB over full scale
	lookahead   = 1024 // samples, 21 ms: the gate is down to 0.3 %
	dcCorner    = 2.0  // Hz, 0.04 dB down at 20 Hz
	headroom    = 24   // of the ±128 that 8.24 holds; state inside a biquad can be about four times larger
)

// pace is how many samples at a rate take the time of one at 48 kHz.
func pace(rate int) int { return max(rate/defaultRate, 1) }

type generator struct {
	out   bytes.Buffer
	data  bytes.Buffer
	next  int    // DM0
	delay [2]int // words of the circular buffer in each bank
	fixed [2]int // of these, for delays that cannot change
	unity int    // address of 1.0
	zero  int    // address of a wide zero
	tiny  int    // address of 2^-24, the last bit of a coefficient
}

func (g *generator) op(format string, args ...any) { fmt.Fprintf(&g.out, "\t"+format+"\n", args...) }

func (g *generator) note(format string, args ...any) {
	s := strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return ' '
		}
		return r
	}, fmt.Sprintf(format, args...))
	fmt.Fprintf(&g.out, "; %s\n", s)
}

// words reserves initialised DM0, so nothing is left at its power-on value.
func (g *generator) words(v ...int32) int {
	at := g.next
	fmt.Fprintf(&g.data, ".dm0 0x%04x", at)
	for _, w := range v {
		fmt.Fprintf(&g.data, ", 0x%08x", uint32(w))
	}
	fmt.Fprintln(&g.data)
	g.next += len(v)
	return at
}

func (g *generator) wide() int { return g.words(0, 0) }

func coefficient(v float64) (int32, error) {
	r := math.RoundToEven(v * (1 << 24))
	if !(math.Abs(r) < 1<<31) {
		return 0, fmt.Errorf("%g does not fit in 8.24", v)
	}
	return int32(r), nil
}

func fromFixed(v int32) float64 { return float64(v) / (1 << 24) }

// Registers: x0 products, m0:m1 a wide factor, m2 a narrow one.
func (g *generator) loadFactor(at int) { g.op("ld.c r0x10, [0x%04x]", at) }
func (g *generator) scale(at int)      { g.op("ld.c r0x04, [0x%04x]", at); g.op("mulw x0, m0, m2") }
func (g *generator) load(x, at int)    { g.op("ld.a r0x%02x, [0x%04x]", 0x61+4*x, at) }
func (g *generator) store(x, at int)   { g.op("st.a r0x%02x, [0x%04x]", 0x61+4*x, at) }

// biquad is transposed direct form II with 64-bit state. The input is read
// from and the output written to the wide word at sig. Low frequencies are tiny
// differences between coefficients; where 8.24 distorts a filter by more than
// warnRounding, each coefficient gets a second word with the next 24 bits.
func (g *generator) biquad(b camilla.Biquad, sig int, rate float64) (camilla.Biquad, error) {
	c, fine, near, exact, err := split(b)
	if err != nil {
		return b, err
	}
	if db, _ := roundingError(b, near, rate); db <= warnRounding {
		g.runBiquad(g.words(c...), 1, sig, 0)
		return near, nil
	}
	at := g.words(c...)
	g.runBiquad(at, 1, sig, g.words(fine...))
	return exact, nil
}

// split rounds the coefficients to 8.24 and gives their next 24 bits, and the
// filters that result without and with those.
func split(b camilla.Biquad) (c, fine []int32, near, exact camilla.Biquad, err error) {
	var short, long [5]float64
	for i, v := range []float64{b.B0, b.B1, b.B2, -b.A1, -b.A2} {
		n, err := coefficient(v)
		if err != nil {
			return nil, nil, b, b, err
		}
		short[i] = fromFixed(n)
		f, _ := coefficient((v - short[i]) * (1 << 24))
		long[i] = short[i] + fromFixed(f)/(1<<24)
		c, fine = append(c, n), append(fine, f)
	}
	as := func(v [5]float64) camilla.Biquad {
		return camilla.Biquad{B0: v[0], B1: v[1], B2: v[2], A1: -v[3], A2: -v[4]}
	}
	return c, fine, as(short), as(long), nil
}

// runBiquad reads five coefficients, stride words apart, and their second words
// at fine unless that is 0.
func (g *generator) runBiquad(co, stride, sig, fine int) {
	s1, s2 := g.wide(), g.wide()
	if fine != 0 && g.tiny == 0 {
		g.tiny = g.words(1)
	}
	// The second words apply to the last factor, 2^-24 times as large.
	small := func(from int, to ...int) {
		if fine == 0 {
			return
		}
		at := g.wide()
		g.scale(g.tiny)
		g.op("nop")
		g.store(0, at)
		g.loadFactor(at)
		for i, x := range to {
			g.scale(fine + (from+i)*stride)
			g.op("nop")
			g.op("add x%d, x%d, x0", x, x)
		}
		g.op("nop")
	}
	g.loadFactor(sig)
	g.scale(co)
	g.load(1, s1)
	g.op("add x1, x1, x0") // y
	if fine == 0 {
		g.store(1, sig)
	}
	g.scale(co + stride)
	g.load(2, s2)
	g.op("add x2, x2, x0")
	g.scale(co + 2*stride)
	g.load(3, g.zero)
	g.op("add x3, x3, x0")
	if fine != 0 {
		small(0, 1, 2, 3)
		g.store(1, sig)
	}
	g.loadFactor(sig)
	g.scale(co + 3*stride)
	g.op("nop")
	g.op("add x2, x2, x0")
	if fine == 0 {
		g.store(2, s1)
	}
	g.scale(co + 4*stride)
	g.op("nop")
	g.op("add x3, x3, x0")
	if fine != 0 {
		small(3, 2, 3)
		g.store(2, s1)
	}
	g.store(3, s2)
}

// line reserves a delay line. The buffers advance one word a sample, so a word
// written at the offset plus n is read n samples later at the offset.
func (g *generator) line(bank, samples int) int {
	at := g.delay[bank]
	g.delay[bank] += samples + 1
	return at
}

func inBuffer(bank, offset int) string {
	if bank == 1 {
		return fmt.Sprintf("[a14+0x%02x].0", offset)
	}
	return fmt.Sprintf("[a13:m0:0x%02x].0", offset)
}

// delayed copies a wide word, samples late.
func (g *generator) delayed(from, to, samples int) {
	bank := 1
	if g.fixed[0] < g.fixed[1] {
		bank = 0
	}
	at := g.line(bank, samples)
	g.fixed[bank] += samples + 1
	g.load(0, from)
	g.op("nop")
	g.op("stl.5 r0x0c, %s", inBuffer(bank, at+samples))
	g.op("nop")
	g.op("ldl.5 r0x0c, %s", inBuffer(bank, at))
	g.op("nop")
	g.store(0, to)
}

// delayPlan says how far the outputs can be delayed. They share one line for each
// channel before the last mixer, which every output pair reads at its own place.
type delayPlan struct {
	draft   bool // only find out what is left in each bank
	free    [2]int
	lines   int
	inDM1   int // lines
	samples int
}

// spread divides the lines over the banks for the longest delay.
func (d *delayPlan) spread() {
	for k := 0; k <= d.lines; k++ {
		n := math.MaxInt
		if k > 0 {
			n = d.free[1]/k - 1
		}
		if k < d.lines {
			n = min(n, d.free[0]/(d.lines-k)-1)
		}
		if n > d.samples {
			d.samples, d.inDM1 = n, k
		}
	}
}

// outputDelays writes signals to delay lines. It returns the addresses of the
// delayed signals by output pair and signal, for those that uses reports.
func (c *compiled) outputDelays(g *generator, frames [2]int, signals []int, names []string, plan *delayPlan, uses func(pair, signal int) bool) [][]int {
	const single = 0x21 // one word, where load and store take two
	bank, at := make([]int, len(signals)), make([]int, len(signals))
	g.note("Output delays")
	for i, sig := range signals {
		if !slices.ContainsFunc(names, func(n string) bool { return uses(slices.Index(names, n), i) }) {
			continue
		}
		if plan.lines < plan.inDM1 {
			bank[i] = 1
		}
		plan.lines++
		at[i] = g.line(bank[i], plan.samples)
		g.load(0, sig)
		g.op("nop")
		g.op("stl.5 r0x0c, %s", inBuffer(bank[i], at[i]+plan.samples))
	}
	// An index only works with the pointer of the same number: i0 with a0, for the
	// buffer in DM0, and i1 with a1 for DM1.
	g.op("ldp.4 a0.0, [0x%04x]", frames[0])
	g.op("ldp.4 a1.0, [0x%04x]", frames[1])
	indexed := [2]string{"[a0:m0:0x80].0", "[a1+0x80].0"}
	fade, _ := coefficient(delayFade / float64(pace(c.program.Rate)))
	up, down := g.words(fade, 0), g.words(-fade, 0)
	index := g.words(0)
	taps := make([][]int, len(names))
	for pair, name := range names {
		taps[pair] = make([]int, len(signals))
		if !slices.ContainsFunc(signals, func(sig int) bool { return uses(pair, slices.Index(signals, sig)) }) {
			continue
		}
		k := &knob{Name: name, Unit: "0.1 ms", Address: g.words(0)}
		for step := 0; ; step++ {
			samples := (step*c.program.Rate + 5000) / 10000
			if samples > plan.samples {
				break
			}
			k.Table = append(k.Table, []int32{int32(samples)})
		}
		c.delays = append(c.delays, k)
		g.note("%s: fade out, change, fade in", name)
		now, level := g.words(0), g.words(1<<24, 0)
		g.op("ld.a r0x%02x, [0x%04x]", single, k.Address)
		g.op("ld.a r0x%02x, [0x%04x]", single+4, now)
		g.load(2, down)
		g.load(3, up)
		g.op("nop")
		g.op("cmp x0, x1")
		g.op("mov.eq x2, x3")
		g.load(3, level)
		g.op("nop")
		g.op("add x3, x3, x2")
		g.load(2, g.unity)
		g.op("nop")
		g.op("cmp x3, x2")
		g.op("mov.gt x3, x2")
		g.load(2, g.zero)
		g.op("nop")
		g.op("cmp x3, x2")
		g.op("mov.lt x3, x2")
		g.op("nop")
		g.store(3, level)
		g.op("cmp x3, x2")
		g.op("mov.eq x1, x0") // the new delay, while silent
		g.op("nop")
		g.op("st.a r0x%02x, [0x%04x]", single+4, now)
		for i := range signals {
			if !uses(pair, i) {
				continue
			}
			g.op("ld.a r0x%02x, [0x%04x]", single, g.words(int32(at[i]+plan.samples)))
			g.op("nop")
			g.op("sub x0, x0, x1")
			g.op("nop")
			g.op("st.a r0x%02x, [0x%04x]", single, index)
			g.op("nop")
			g.op("ldp.3 a%d.0, [0x%04x]", bank[i], index)
			g.op("nop")
			g.op("nop")
			g.op("ld.5 r0x0c, %s", indexed[bank[i]])
			g.op("nop")
			tap := g.wide()
			g.store(0, tap)
			g.loadFactor(tap)
			g.scale(level)
			g.op("nop")
			g.store(0, tap)
			taps[pair][i] = tap
		}
	}
	return taps
}

// clip limits x0 to two wide words.
func (g *generator) clip(most, least int) {
	g.load(1, most)
	g.op("nop")
	g.op("cmp x0, x1")
	g.op("mov.gt x0, x1")
	g.load(1, least)
	g.op("nop")
	g.op("cmp x0, x1")
	g.op("mov.lt x0, x1")
	g.op("nop")
}

func (g *generator) gain(v float64, from int) error {
	c, err := coefficient(v)
	if err != nil {
		return err
	}
	g.loadFactor(from)
	g.scale(g.words(c))
	return nil
}

type control struct {
	Address int     `json:"address"`
	Format  string  `json:"format"`
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Initial float64 `json:"initial"`
	Meaning string  `json:"meaning"`
	Count   int     `json:"count,omitempty"` // words, if more than one
}

type compiled struct {
	source   string
	img      *image
	program  *camilla.Program // with the coefficients as rounded
	controls map[string]control
	knobs    []*knob // filters
	delays   []*knob // output pairs
	steps    int     // instructions per sample
	limit    int
	used     [2]int // words of each bank
	memory   int
}

type compileOptions struct {
	volume  float64 // dB
	muted   bool
	keepDC  bool // for tests; see blockDC
	knobs   []knobRange
	cross   *crossover
	levels  bool // of each output pair, on top of the volume
	balance bool // between the two inputs
	delays  bool // of each output pair, as long as memory allows
	memory  int  // words in each bank, if more than the board's chip is sure to have
}

// blockDC is a gentle high-pass on every input, because a constant level can
// damage a woofer. Muting without a clock (see compile) leaves little for it to do.
func blockDC(p *camilla.Program) camilla.Step {
	k := math.Tan(math.Pi * dcCorner / float64(p.Rate))
	b := camilla.Biquad{B0: 1 / (1 + k), B1: -1 / (1 + k), A1: (k - 1) / (k + 1)}
	step := camilla.Step{Name: "DC blocker, not part of the configuration", Filters: []camilla.Filter{{Name: "DC blocker", Biquad: &b}}}
	for ch := range p.Inputs {
		step.Channels = append(step.Channels, ch)
	}
	return step
}

// knobRange asks for a filter whose gain can change while it runs, in whole dB.
type knobRange struct {
	name     string
	min, max int
}

func parseKnob(v string) (k knobRange, err error) {
	name, limits, ok := strings.Cut(v, "=")
	k = knobRange{name, -10, 10}
	if ok {
		low, high, _ := strings.Cut(limits, ":")
		var err2 error
		k.min, err = strconv.Atoi(low)
		k.max, err2 = strconv.Atoi(high)
		err = errors.Join(err, err2)
	}
	if err != nil || name == "" || k.min >= k.max || k.min < -60 || k.max > 20 {
		return k, fmt.Errorf("knob %q: want a filter name and a range within -60 to 20 dB, as in bass=-10:10", v)
	}
	return k, nil
}

// crossover asks for a selector that tunes the named filters together, or takes
// all of them out.
type crossover struct {
	names    []string
	min, max int // Hz
}

const crossoverStep = 5 // Hz

func parseCrossover(v string) (*crossover, error) {
	names, limits, _ := strings.Cut(v, "=")
	low, high, _ := strings.Cut(limits, ":")
	c := &crossover{names: strings.Split(names, ",")}
	var err, err2 error
	c.min, err = strconv.Atoi(low)
	c.max, err2 = strconv.Atoi(high)
	if err != nil || err2 != nil || slices.Contains(c.names, "") || c.min < 20 || c.max > 500 || c.min >= c.max || (c.max-c.min)%crossoverStep != 0 {
		return nil, fmt.Errorf("crossover %q: want filter names and a range within 20 to 500 Hz in steps of %d, as in low,high=40:80", v, crossoverStep)
	}
	return c, nil
}

// newCrossover designs the filters at every frequency. The last word of a row is
// how much of them is heard: 0 when off. Their coefficients cannot pass through
// "no filter" instead, because that path has strong resonances.
func newCrossover(p *camilla.Program, want *crossover) (*knob, error) {
	k := &knob{Name: "crossover", Unit: "choice", Choices: []string{"Off"}, cover: map[string][]int{}, isCross: true}
	var found []camilla.Filter
	for _, name := range want.names {
		i := -1
		for _, s := range p.Steps {
			if i = slices.IndexFunc(s.Filters, func(f camilla.Filter) bool { return f.Name == name }); i >= 0 {
				found = append(found, s.Filters[i])
				break
			}
		}
		if i < 0 {
			return nil, fmt.Errorf("no filter %q in the pipeline for the crossover", name)
		}
		if f := found[len(found)-1]; f.WithFreq == nil || f.Freq != found[0].Freq {
			return nil, fmt.Errorf("filter %q cannot be part of the crossover: it needs the same freq as the others", name)
		}
	}
	at := int(found[0].Freq)
	if float64(at) != found[0].Freq || at < want.min || at > want.max || (at-want.min)%crossoverStep != 0 {
		return nil, fmt.Errorf("the crossover's freq must be from %d to %d Hz in steps of %d", want.min, want.max, crossoverStep)
	}
	k.Initial = 1 + (at-want.min)/crossoverStep
	rows := [][]camilla.Filter{nil}
	for hz := want.min; hz <= want.max; hz += crossoverStep {
		k.Choices = append(k.Choices, fmt.Sprintf("%d Hz", hz))
		var all []camilla.Filter
		for i, name := range want.names {
			parts, err := found[i].WithFreq(float64(hz))
			if err != nil {
				return nil, fmt.Errorf("filter %q at %d Hz: %w", name, hz, err)
			}
			k.cover[name] = nil
			for _, f := range parts {
				if f.Biquad == nil {
					return nil, fmt.Errorf("filter %q cannot be part of the crossover", name)
				}
				// Linkwitz-Riley filters repeat a biquad, which can share its coefficients.
				same := slices.IndexFunc(all, func(o camilla.Filter) bool { return *o.Biquad == *f.Biquad })
				if same < 0 {
					same, all = len(all), append(all, f)
				}
				k.cover[name] = append(k.cover[name], same)
			}
		}
		rows = append(rows, all)
	}
	for _, row := range rows[1:] {
		for _, f := range row {
			_, _, near, _, err := split(*f.Biquad)
			if err != nil {
				return nil, fmt.Errorf("crossover: %w", err)
			}
			if db, _ := roundingError(*f.Biquad, near, float64(p.Rate)); db > warnRounding {
				k.fine = true
			}
		}
	}
	for i, row := range rows {
		on := int32(1 << 24)
		if i == 0 { // keeps the filters where they are configured
			row, on = slices.Clone(rows[k.Initial]), 0
		}
		if err := k.add(row, float64(p.Rate)); err != nil {
			return nil, fmt.Errorf("crossover: %w", err)
		}
		k.Table[i] = append(k.Table[i], on)
	}
	for j := range k.filters[0] {
		k.filters[0][j].Biquad = &camilla.Biquad{B0: 1}
	}
	return k, nil
}

const levelRange = 12 // dB either way

// newLevel sets a pair of outputs apart from the volume.
func newLevel(name string, outputs []int) *knob {
	k := &knob{Name: name, Unit: "dB", Min: -levelRange, Outputs: outputs}
	for db := -levelRange; db <= levelRange; db++ {
		c, _ := coefficient(math.Pow(10, float64(db)/20))
		k.Table = append(k.Table, []int32{c})
	}
	return k
}

// newBalance turns down the left input for positive values, else the right one.
func newBalance() *knob {
	k := &knob{Name: "balance", Unit: "dB", Min: -levelRange}
	for db := -levelRange; db <= levelRange; db++ {
		left, _ := coefficient(math.Pow(10, float64(min(-db, 0))/20))
		right, _ := coefficient(math.Pow(10, float64(min(db, 0))/20))
		k.Table = append(k.Table, []int32{left, right})
	}
	return k
}

// knob is such a filter, or the delay of an output pair. A program sets it by
// writing one row of Table to Address: all coefficients of the filter at that gain,
// or a number of samples. A Loudness filter always is one. Its rows go from no boost
// to all of it, to be picked by how far the volume is below Reference.
type knob struct {
	Name    string    `json:"name"`
	Address int       `json:"address"`
	Unit    string    `json:"unit"` // dB, 0.1 ms, loudness or choice
	Min     int       `json:"min"`  // of the first row, then one more a row
	Initial int       `json:"initial"`
	Table   [][]int32 `json:"table"`

	Reference *float64 `json:"reference,omitempty"` // dB
	Choices   []string `json:"choices,omitempty"`   // names of the rows
	Outputs   []int    `json:"outputs,omitempty"`   // whose level this is, not a filter

	now     int // the coefficients in use, wide
	filters [][]camilla.Filter
	cover   map[string][]int // which of these each part of a named filter uses
	fine    bool             // biquads have second words, after the first five
	isCross bool
}

// part finds what the j-th filter of a step uses, or -1 if it is not of this knob.
func (k *knob) part(filters []camilla.Filter, j int) (index int, first, last bool) {
	list := k.cover[filters[j].Name]
	n := 0
	for i := j; i > 0 && filters[i-1].Name == filters[j].Name; i-- {
		n++
	}
	n %= len(list)
	return list[n], n == 0, n == len(list)-1
}

// biquadWords is the space of a biquad in a row.
func (k *knob) biquadWords() int {
	if k.fine {
		return 10
	}
	return 5
}

// loudnessRows is the number of steps from no loudness boost to all of it: one for
// every half dB of volume, as slopify-dsp has.
const loudnessRows = 2 * camilla.LoudnessRange

// newLoudness designs a Loudness filter at every share of its boost.
func (c *compiled) newLoudness(f camilla.Filter, volume float64) (*knob, error) {
	k := &knob{Name: f.Name, Unit: "loudness", Reference: &f.Loudness.Reference, cover: map[string][]int{},
		Initial: int(math.Round(loudnessRows * f.Loudness.Share(volume)))}
	for row := range loudnessRows + 1 {
		parts := f.Loudness.At(float64(row) / loudnessRows)
		for i := range parts {
			parts[i].Name = f.Name
		}
		if row == 0 {
			for i := range parts {
				k.cover[f.Name] = append(k.cover[f.Name], i)
			}
		}
		if err := k.add(parts, float64(c.program.Rate)); err != nil {
			return nil, fmt.Errorf("filter %q: %w", f.Name, err)
		}
	}
	return k, nil
}

// newKnob finds the filter and designs it at every gain.
func newKnob(p *camilla.Program, want knobRange) (*knob, error) {
	for _, s := range p.Steps {
		for _, f := range s.Filters {
			if f.Name != want.name {
				continue
			}
			if f.Loudness != nil {
				return nil, fmt.Errorf("filter %q is a knob without asking for it", f.Name)
			}
			k := &knob{Name: want.name, Unit: "dB", Min: want.min, Initial: int(f.DB), cover: map[string][]int{want.name: {0}}}
			if f.WithGain == nil {
				return nil, fmt.Errorf("filter %q cannot be a knob: it has no gain in dB", k.Name)
			}
			if float64(k.Initial) != f.DB || k.Initial < want.min || k.Initial > want.max {
				return nil, fmt.Errorf("filter %q: its gain must be a whole number from %d to %d dB", k.Name, want.min, want.max)
			}
			for db := want.min; db <= want.max; db++ {
				at, err := f.WithGain(float64(db))
				if err == nil {
					err = k.add([]camilla.Filter{at}, float64(p.Rate))
				}
				if err != nil {
					return nil, fmt.Errorf("filter %q at %d dB: %w", k.Name, db, err)
				}
			}
			return k, nil
		}
	}
	return nil, fmt.Errorf("no filter %q in the pipeline to make a knob of", want.name)
}

// add appends a row with the coefficients of all parts, biquads first.
func (k *knob) add(parts []camilla.Filter, rate float64) error {
	var row []int32
	for i, f := range parts {
		if f.Biquad == nil {
			c, err := coefficient(*f.Gain)
			if err != nil {
				return err
			}
			row = append(row, c)
			continue
		}
		c, fine, near, exact, err := split(*f.Biquad)
		if err != nil {
			return err
		}
		row, parts[i].Biquad = append(row, c...), &near
		if k.fine {
			row, parts[i].Biquad = append(row, fine...), &exact
		}
		if e, hz := roundingError(*f.Biquad, *parts[i].Biquad, rate); e > maxRounding {
			return fmt.Errorf("rounding its coefficients changes it by %.1f dB at %.0f Hz, which a knob cannot avoid", e, hz)
		}
	}
	k.Table, k.filters = append(k.Table, row), append(k.filters, parts)
	return nil
}

// withKnobs is the program with every knob at the gain that pick returns.
func (c *compiled) withKnobs(pick func(*knob) int) *camilla.Program {
	p := *c.program
	p.Steps = slices.Clone(p.Steps)
	for i := range p.Steps {
		s := &p.Steps[i]
		s.Filters = slices.Clone(s.Filters)
		for j, f := range s.Filters {
			if k := c.knob(f.Name); k != nil {
				n, _, _ := k.part(c.program.Steps[i].Filters, j)
				s.Filters[j] = k.filters[pick(k)-k.Min][n]
				s.Filters[j].Name = f.Name
			}
		}
	}
	return &p
}

func (c *compiled) knob(name string) *knob {
	for _, k := range c.knobs {
		if k.cover[name] != nil {
			return k
		}
	}
	return nil
}

func compile(p *camilla.Program, b board, opt compileOptions) (*compiled, error) {
	limit, err := chipWords(b.chip)
	if err != nil {
		return nil, err
	}
	if opt.memory != 0 {
		if opt.memory < limit || opt.memory > dataWords {
			return nil, fmt.Errorf("memory must be from %d to %d words in each bank", limit, dataWords)
		}
		limit = opt.memory
	}
	if !opt.delays {
		return generate(p, b, opt, limit, nil)
	}
	draft := &delayPlan{draft: true}
	if _, err := generate(p, b, opt, limit, draft); err != nil {
		return nil, err
	}
	draft.spread()
	return generate(p, b, opt, limit, &delayPlan{inDM1: draft.inDM1, samples: draft.samples})
}

func generate(p *camilla.Program, b board, opt compileOptions, limit int, plan *delayPlan) (*compiled, error) {
	if p.Inputs != len(b.inputs) {
		return nil, fmt.Errorf("the board has %d inputs", len(b.inputs))
	}
	if p.Outputs > len(b.outputs) {
		return nil, fmt.Errorf("the pipeline ends with %d channels, the board has %d outputs", p.Outputs, len(b.outputs))
	}
	if !(opt.volume <= 0) {
		return nil, errors.New("the starting volume must be 0 dB or less")
	}
	if p.Rate <= 0 {
		return nil, errors.New("no sample rate")
	}
	if !opt.keepDC {
		with := *p
		with.Steps = append([]camilla.Step{blockDC(p)}, p.Steps...)
		p = &with
	}
	c := &compiled{limit: coreClock / p.Rate, controls: map[string]control{}, memory: limit}
	rounded := *p
	rounded.Steps = nil
	c.program = &rounded
	lastMix := -1
	for i, s := range p.Steps {
		if s.Mix != nil {
			lastMix = i
		}
	}
	g := &generator{next: firstData}
	start := math.Pow(10, opt.volume/20)
	vol, _ := coefficient(start)
	mute := int32(0)
	if opt.muted {
		mute = 1 << 24
	}
	volume, muted := g.words(vol), g.words(mute)
	c.controls["volume"] = control{volume, "8.24", 0, 1, fromFixed(vol), "linear gain, 0 to 1; larger values act as 1", 0}
	c.controls["mute"] = control{muted, "8.24", 0, 1, fromFixed(mute), "0 plays, 1 mutes", 0}
	g.unity, g.zero = g.words(1<<24, 0), g.wide()
	ramp, _ := coefficient(volumeRamp / float64(pace(p.Rate)))
	rampAt, level, scratch, change := g.words(ramp), g.wide(), g.wide(), g.wide()
	most, least := g.words(1<<24-1, 0), g.words(-1<<24, 0)
	// stp.4 writes four words, the last one 0. The length is known at the end.
	g.next = (g.next + 3) &^ 3
	frame0, frame1 := g.words(0, 0, 0, 0), g.words(0, 0, 0, 0)

	g.note("Volume and mute: approach the target gradually, without clicks.")
	g.op("ld.c r0x00, [0x%04x]", volume)
	g.op("ld.c r0x40, [0x%04x]", muted)
	g.op("mul x0, m0, n0")
	g.op("ld.a r0x29, [0x%04x]", volume)
	g.op("sub x2, x2, x0")
	g.load(0, g.unity)
	g.op("nop")
	g.op("cmp x2, x0")
	g.op("mov.gt x2, x0")
	g.load(0, g.zero)
	g.op("nop")
	g.op("cmp x2, x0")
	g.op("mov.lt x2, x0")
	g.load(1, level)
	g.op("nop")
	g.op("sub x2, x2, x1")
	g.store(2, scratch)
	g.loadFactor(scratch)
	g.scale(rampAt)
	g.op("nop")
	g.op("add x1, x1, x0")
	g.store(1, level)

	// When the Raspberry Pi stops its clock, the sample rate converter slows down
	// and then holds a sample. On a Beocreate ASRC_LOCK clears before that is
	// heard, and is set 150 ms after the clock returns. Delaying the audio lets
	// the gate close on the last good samples. Two ramps in series start smoothly.
	g.note("Input clock: 1 opens the gate, 0 closes it")
	gateAt := g.words(int32(gateRamp * (1 << 24) / float64(pace(p.Rate))))
	first, gate := g.wide(), g.wide()
	g.op("sys 0x02")
	g.op("ld.c r0x00, [0x%04x]", asrcLock)
	g.op("st.c r0x00, [0x%04x]", scratch)
	g.op("sys 0x03")
	g.op("ld.c r0x00, [0x%04x]", g.zero)
	g.op("st.c r0x00, [0x%04x]", scratch+1)
	g.load(0, scratch)
	g.load(1, g.words(int32(b.lock), 0))
	g.op("nop")
	g.op("and x0, x0, x1")
	g.load(1, g.zero)
	g.load(2, g.unity)
	g.op("nop")
	g.op("cmp x0, x1")
	g.op("mov.eq x2, x1")
	for _, stage := range []int{first, gate} {
		g.load(1, stage)
		g.op("nop")
		g.op("sub x2, x2, x1")
		g.op("nop")
		g.store(2, scratch)
		g.loadFactor(scratch)
		g.scale(gateAt)
		g.op("nop")
		g.op("add x1, x1, x0")
		g.op("nop")
		g.store(1, stage)
		g.load(2, stage)
	}

	g.note("Inputs")
	signals := make([]int, p.Inputs)
	for ch, reg := range b.inputs {
		g.op("ld.c r0x00, [0x%04x]", reg)
		raw := g.wide() // the low word stays 0
		g.op("st.c r0x00, [0x%04x]", raw)
		signals[ch] = g.wide()
		g.delayed(raw, signals[ch], lookahead*pace(p.Rate))
		g.loadFactor(signals[ch])
		g.scale(gate)
		g.op("nop")
		g.store(0, signals[ch])
	}

	// Every coefficient of a knob approaches its target by the same fraction. All
	// filters on the way from one stable filter to another are stable.
	for _, want := range opt.knobs {
		k, err := newKnob(p, want)
		if err != nil {
			return nil, err
		}
		if c.knob(k.Name) != nil {
			return nil, fmt.Errorf("knob %q is listed twice", k.Name)
		}
		c.knobs = append(c.knobs, k)
	}
	if opt.cross != nil {
		k, err := newCrossover(p, opt.cross)
		if err != nil {
			return nil, err
		}
		for _, name := range append(slices.Clone(opt.cross.names), k.Name) {
			if c.knob(name) != nil {
				return nil, fmt.Errorf("%q is already another knob", name)
			}
		}
		c.knobs = append(c.knobs, k)
	}
	for _, s := range p.Steps {
		for _, f := range s.Filters {
			if f.Loudness == nil || c.knob(f.Name) != nil {
				continue
			}
			k, err := c.newLoudness(f, opt.volume)
			if err != nil {
				return nil, err
			}
			c.knobs = append(c.knobs, k)
		}
	}
	var balance *knob
	if opt.balance {
		balance = newBalance()
		if p.Inputs != 2 || c.knob(balance.Name) != nil {
			return nil, errors.New("balance needs two inputs, and no knob of that name")
		}
		c.knobs = append(c.knobs, balance)
	}
	outputs := p.Inputs
	if lastMix >= 0 {
		outputs = len(p.Steps[lastMix].Mix)
	}
	trims := make([]*knob, len(b.pairs))
	for pair, name := range b.pairs {
		if !opt.levels || 2*pair >= outputs {
			continue
		}
		name = strings.TrimSuffix(name, "_delay")
		if c.knob(name) != nil {
			return nil, fmt.Errorf("knob %q has the name of an output", name)
		}
		trims[pair] = newLevel(name, []int{2 * pair, 2*pair + 1})
		c.knobs = append(c.knobs, trims[pair])
	}
	if len(c.knobs) > 0 {
		half := g.words(math.MinInt32) // the last bit then rounds instead of ending one short
		for _, k := range c.knobs {
			g.note("Knob: %s", k.Name)
			row := k.Table[k.Initial-k.Min]
			k.Address, k.now = g.words(row...), g.next
			for _, v := range row {
				g.words(v, math.MinInt32)
			}
			g.op("ld.c r0x00, [0x%04x]", half)
			g.op("st.c r0x00, [0x%04x]", scratch+1)
			for i := range row {
				g.op("ld.c r0x00, [0x%04x]", k.Address+i)
				g.op("st.c r0x00, [0x%04x]", scratch)
				g.load(2, scratch)
				g.load(1, k.now+2*i)
				g.op("nop")
				g.op("sub x2, x2, x1")
				g.op("nop")
				g.store(2, change)
				g.loadFactor(change)
				g.scale(rampAt)
				g.op("nop")
				g.op("add x1, x1, x0")
				g.op("nop")
				g.store(1, k.now+2*i)
			}
		}
	}

	if balance != nil {
		g.note("Balance")
		for ch, sig := range signals {
			g.loadFactor(sig)
			g.scale(balance.now + 2*ch)
			g.op("nop")
			g.store(0, sig)
		}
	}

	for i, s := range p.Steps {
		g.note("%d: %s", i, s.Name)
		if s.Mix != nil {
			next := make([]int, len(s.Mix))
			var taps [][]int
			if plan != nil && i == lastMix {
				// Later steps treat every channel by itself, so delaying here is the same.
				taps = c.outputDelays(g, [2]int{frame0, frame1}, signals, b.pairs, plan, func(pair, from int) bool {
					return slices.ContainsFunc(s.Mix[min(2*pair, len(s.Mix)):min(2*pair+2, len(s.Mix))], func(gains []float64) bool { return gains[from] != 0 })
				})
			}
			for to, gains := range s.Mix {
				sources := signals
				if taps != nil {
					sources = taps[to/2]
				}
				g.load(1, g.zero)
				for from, v := range gains {
					switch v {
					case 0:
					case 1, -1:
						g.load(0, sources[from])
						g.op("nop")
						g.op("%s x1, x1, x0", map[float64]string{1: "add", -1: "sub"}[v])
					default:
						if err := g.gain(v, sources[from]); err != nil {
							return nil, fmt.Errorf("%s: %w", s.Name, err)
						}
						g.op("nop")
						g.op("add x1, x1, x0")
					}
				}
				next[to] = g.wide()
				g.op("nop")
				g.store(1, next[to])
			}
			signals = next
		}
		kept := s
		kept.Filters = append([]camilla.Filter(nil), s.Filters...)
		for _, ch := range s.Channels {
			dry := 0
			for j, f := range s.Filters {
				g.note("channel %d: %s", ch, f.Name)
				var err error
				switch k := c.knob(f.Name); {
				case k != nil:
					n, first, last := k.part(s.Filters, j)
					kept.Filters[j] = k.filters[k.Initial-k.Min][n]
					kept.Filters[j].Name = f.Name
					now, fine := k.now+2*k.biquadWords()*n, 0 // after the biquads before it
					if k.isCross && first {
						dry = g.wide()
						g.load(0, signals[ch])
						g.op("nop")
						g.store(0, dry)
					}
					if f.Biquad != nil {
						if k.fine {
							fine = now + 2*5
						}
						g.runBiquad(now, 2, signals[ch], fine)
						if k.isCross && last { // from without to with the filter
							g.load(2, signals[ch])
							g.load(1, dry)
							g.op("nop")
							g.op("sub x2, x2, x1")
							g.op("nop")
							g.store(2, change)
							g.loadFactor(change)
							g.scale(k.now + 2*(len(k.Table[0])-1))
							g.op("nop")
							g.op("add x0, x0, x1")
							g.op("nop")
							g.store(0, signals[ch])
						}
						break
					}
					g.loadFactor(signals[ch])
					g.scale(now)
					g.op("nop")
					g.store(0, signals[ch])
				case f.Biquad != nil:
					var q camilla.Biquad
					q, err = g.biquad(*f.Biquad, signals[ch], float64(p.Rate))
					kept.Filters[j].Biquad = &q
				case f.Gain != nil:
					err = g.gain(*f.Gain, signals[ch])
					g.op("nop")
					g.store(0, signals[ch])
				case f.Delay > 0:
					g.delayed(signals[ch], signals[ch], f.Delay)
				}
				if err != nil {
					return nil, fmt.Errorf("filter %q: %w", f.Name, err)
				}
			}
		}
		rounded.Steps = append(rounded.Steps, kept)
	}

	if plan != nil && lastMix < 0 {
		taps := c.outputDelays(g, [2]int{frame0, frame1}, signals, b.pairs, plan, func(pair, ch int) bool { return ch/2 == pair })
		for ch := range signals {
			signals[ch] = taps[ch/2][ch]
		}
	}

	g.note("Outputs: limit, volume, limit")
	finals := g.words(make([]int32, len(b.outputs))...)
	c.controls["outputs"] = control{finals, "8.24", -1, 1, 0, "read only; what each output of the board plays, in order", len(b.outputs)}
	headMost, headLeast := g.words(outputLimit<<24, 0), g.words(-outputLimit<<24, 0)
	for ch, reg := range b.outputs {
		if ch >= len(signals) {
			g.op("ld.c r0x00, [0x%04x]", g.zero)
			g.op("st.c r0x00, [0x%04x]", reg)
			continue
		}
		// The volume comes last, so that no fault before it can be louder than the
		// first limit times the volume.
		g.load(0, signals[ch])
		g.clip(headMost, headLeast)
		g.store(0, scratch)
		g.loadFactor(scratch)
		g.scale(level)
		g.op("nop")
		if trim := trims[ch/2]; trim != nil {
			g.store(0, scratch)
			g.loadFactor(scratch)
			g.scale(trim.now)
			g.op("nop")
		}
		g.clip(most, least)
		g.op("st.a r0x21, [0x%04x]", finals+ch)
		g.op("ld.c r0x00, [0x%04x]", finals+ch)
		g.op("st.c r0x00, [0x%04x]", reg)
	}

	g.next = (g.next + 3) &^ 3 // the buffer in DM0 follows the data
	c.used = [2]int{g.next + g.delay[0], g.delay[1]}
	for bank, n := range c.used {
		if n > limit {
			return nil, fmt.Errorf("needs %d words of data and delay memory in DM%d, there are %d", n, bank, limit)
		}
	}
	if plan != nil && plan.draft {
		plan.free = [2]int{limit - g.next - g.fixed[0], limit - g.fixed[1]}
		return nil, nil
	}
	length := [2]int{max(g.delay[0], 1), max(g.delay[1], 1)}
	c.controls["position"] = control{frame1, "integer", 0, float64(length[1] - 1), 0, "read only; changes every sample while the program runs", 0}
	c.source = fmt.Sprintf(programFrame, g.data.String(), length[0], g.next, length[1], frame1, frame0, g.out.String(), frame0, frame1)
	for _, f := range [][4]int{{frame0, g.next, g.next, length[0]}, {frame1, 0, 0, length[1]}} {
		c.source = strings.Replace(c.source, fmt.Sprintf(".dm0 0x%04x, 0x00000000, 0x00000000, 0x00000000, 0x00000000\n", f[0]),
			fmt.Sprintf(".dm0 0x%04x, %d, %d, %d, 0\n", f[0], f[1], f[2], f[3]), 1)
	}
	var err error
	if c.img, err = assembleImage(strings.NewReader(c.source)); err != nil {
		return nil, fmt.Errorf("generated program: %w", err)
	}
	if h := hazards(c.img.program); h != nil {
		return nil, fmt.Errorf("generated program: %s", h[0])
	}
	if err := c.img.fits(b.chip); err != nil {
		return nil, err
	}
	settings := []*camilla.Program{c.program}
	if c.knobs != nil {
		settings = []*camilla.Program{
			c.withKnobs(func(k *knob) int { return k.Min + len(k.Table) - 1 }), c.withKnobs(func(k *knob) int { return k.Min })}
	}
	for _, p := range settings {
		if err := c.checkLevels(p); err != nil {
			return nil, err
		}
	}
	m, err := newMachine(c.img)
	if err != nil {
		return nil, err
	}
	m.words = limit
	for range 2 { // the first frame includes the startup code
		if err := m.runFrame(); err != nil {
			return nil, fmt.Errorf("generated program: %w", err)
		}
	}
	if c.steps = m.steps; c.steps > c.limit {
		return nil, fmt.Errorf("needs %d instructions per sample, there is time for %d at %d Hz", c.steps, c.limit, p.Rate)
	}
	return c, nil
}

const (
	warnRounding = 0.1 // dB
	maxRounding  = 1.0
)

// roundingError is the largest change in dB that rounded coefficients make to a
// filter, and where.
func roundingError(want, got camilla.Biquad, rate float64) (db, at float64) {
	if !got.Stable() {
		return math.Inf(1), 0
	}
	worst := 0.0
	for f := 10.0; f < rate/2; f *= 1.02 {
		w := want.Response(f / rate)
		// Relative to the filter, but not to its -60 dB depths.
		if e := cmplx.Abs(got.Response(f/rate)-w) / max(cmplx.Abs(w), 1e-3); e > worst {
			worst, at = e, f
		}
	}
	return 20 * math.Log10(1+worst), at
}

// checkLevels finds the largest value any input could produce at each point,
// as the sum of its impulse response. Beyond 8.24 the arithmetic wraps around.
func (c *compiled) checkLevels(p *camilla.Program) error {
	// Run reports the points of each sample in the same order.
	type point struct {
		channel int
		name    string
	}
	var points []point
	for _, s := range p.Steps {
		if s.Mix != nil {
			for ch := range s.Mix {
				points = append(points, point{ch, s.Name})
			}
		}
		for _, ch := range s.Channels {
			for _, f := range s.Filters {
				points = append(points, point{ch, f.Name})
			}
		}
	}
	sum := make([]float64, len(points))
	for ch := range p.Inputs {
		in := make([][]float64, p.Inputs)
		for i := range in {
			in[i] = make([]float64, p.Rate)
		}
		in[ch][0] = 1
		n := 0
		p.Run(in, func(v float64) {
			sum[n] += math.Abs(v)
			if n++; n == len(sum) {
				n = 0
			}
		})
	}
	for i, v := range sum {
		if !(v <= headroom) {
			return fmt.Errorf("channel %d can reach %.0f times full scale after %q and overflow; reduce the gain",
				points[i].channel, v, points[i].name)
		}
	}
	return nil
}

// The startup sequence is common to all the published programs.
const programFrame = `; Compiled by slopify-dspc from a CamillaDSP configuration.
%s
	sys 0x02
	ld.c r0x00, [0xdcdc]
	st.c r0x00, [0xffd2]
	st.c r0x00, [0xffd0]
	st.c r0x00, [0xf450]
	st.c r0x00, [0xf400]
	li r0x238, 0
	li r0x230, 0
	li r0x23c, 0x10
	li r0x220, 0
	ldp.4 a0.0, [0xdce0]	; clear the delay memory
	ld.c r0x00, [0xdcdc]
	li r0x283, %d
	li r0x300, %d
	loopr 0x00, cleared0
	st.6 r0x00, [a0:m4:0x01].0
cleared0:
	li r0x283, %d
	li r0x300, 0
	loopr 0x00, cleared1
	st.6 r0x00, [a0]+0x01.0
cleared1:
	li r0x200, sample
	st.c r0x00, [0xffc1]
	li r0x200, 1
	st.c r0x00, [0xf462]
	li r0x200, 0
	st.c r0x00, [0xf462]
	li r0x200, 2
	st.c r0x00, [0xffd1]
	sys 0x03
	st.c r0x00, [0xffd2]

wait:	sys 0x05
	nop
	nop
	br 0x01, wait
	nop
sample:
	nop
	ldp.4 a14.0, [0x%04x]
	ldp.4 a13.0, [0x%04x]
	nop
%s
	adda a13, 1
	adda a14, 1
	nop
	stp.4 a13.0, [0x%04x]
	stp.4 a14.0, [0x%04x]
	sys 0x02
	ld.c r0x10, [0xf460]
	br 0xc2, 0
	nop
	nop
`

// compileFile reports whether a configuration fits and, with an output name,
// writes assembly (.s), or a boot image and its list of controls.
func compileFile(info io.Writer, path, name, profile, out string, rate int, opt compileOptions) error {
	b, ok := boards[name]
	if !ok {
		return fmt.Errorf("unknown board %q", name)
	}
	image := out != "" && filepath.Ext(out) != ".s"
	src, err := readFile(path)
	if err != nil {
		return err
	}
	var settings *selfboot.Image
	if profile != "" {
		raw, err := readFile(profile)
		if err != nil {
			return err
		}
		if isXML(profile) {
			if raw, err = bootFromXML(raw); err != nil {
				return fmt.Errorf("%s: %w", profile, err)
			}
		}
		if _, settings, err = parseBoot(raw); err != nil {
			return fmt.Errorf("%s: %w", profile, err)
		}
		if pulse, _ := settings.Register(selfboot.StartPulse); rate == 0 {
			if rate = pulseRate[pulse]; rate == 0 {
				return fmt.Errorf("%s: unknown sample rate (START_PULSE %d)", profile, pulse)
			}
		} else if rate != pulseRate[pulse] {
			change, err := b.settings(rate)
			if err != nil {
				return err
			}
			for _, r := range change {
				settings.SetRegister(r.Addr, uint16(r.Words[0]))
			}
		}
	}
	if rate == 0 {
		rate = defaultRate
	}
	blocks, err := b.settings(rate)
	if err != nil {
		return err
	}
	if image && settings == nil {
		// Enough to load into a running DSP, which keeps its other settings.
		settings = selfboot.New(blocks...)
		fmt.Fprintln(info, "without -profile the image is only for slopify-dsp, not for an EEPROM")
	}
	p, err := camilla.Parse(src, rate, len(b.inputs))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	c, err := compile(p, b, opt)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if rate > maxSPDIFRate && p.Outputs > 4 {
		fmt.Fprintf(info, "warning: the S/PDIF output is off, it reaches %d Hz\n", maxSPDIFRate)
	}
	fmt.Fprintf(info, "%s at %d Hz: %d of %d instructions per sample; %d and %d of %d words in each memory bank\n",
		name, rate, c.steps, c.limit, c.used[0], c.used[1], c.memory)
	for _, k := range c.delays {
		fmt.Fprintf(info, "%s: up to %d ms\n", k.Name, (len(k.Table)-1)/10)
	}
	for ch := range p.Outputs {
		fmt.Fprintf(info, "channel %d -> output %s\n", ch, b.labels[ch])
	}
	if out == "" {
		return nil
	}
	if !image {
		return os.WriteFile(out, []byte(c.source), 0o644)
	}
	data, err := buildBoot(c.img, settings)
	if err != nil {
		return err
	}
	list, err := json.Marshal(map[string]any{
		"board": name, "rate": rate, "controls": c.controls, "knobs": append(slices.Clone(c.knobs), c.delays...),
		"image_sha256": fmt.Sprintf("%x", sha256.Sum256(data)),
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, data, 0o644); err != nil {
		return err
	}
	return os.WriteFile(strings.TrimSuffix(out, filepath.Ext(out))+".controls.json", append(list, '\n'), 0o644)
}
