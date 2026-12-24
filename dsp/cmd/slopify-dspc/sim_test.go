package main

import (
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const audioInput = 0xfc30

func assembleString(t *testing.T, src string) *image {
	t.Helper()
	img, err := assembleImage(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func fixed(f float64) int32 { return int32(math.Round(f * (1 << 24))) }

// section is one biquad in the DSP's order: b2, b1, b0, a2, a1.
type section [5]float64

func cascade(in []float64, sections []section) []float64 {
	out := slices.Clone(in)
	for _, c := range sections {
		var x1, x2, y1, y2 float64
		for i, x := range out {
			y := c[0]*x2 + c[1]*x1 + c[2]*x + c[3]*y2 + c[4]*y1
			x2, x1, y2, y1 = x1, x, y1, y
			out[i] = y
		}
	}
	return out
}

func TestExampleBiquad(t *testing.T) {
	src, err := os.ReadFile("../../examples/biquad.s")
	if err != nil {
		t.Fatal(err)
	}
	img := assembleString(t, string(src))
	if h := hazards(img.program); h != nil {
		t.Error(h)
	}
	roundTrip(t, img.program)
	var c section
	for i := range c {
		c[i] = float64(int32(img.dm[0][0x20+i])) / (1 << 24)
	}
	r := rand.New(rand.NewPCG(1, 1))
	for ch := range 2 {
		in := make([]float64, 500)
		for i := range in {
			in[i] = float64(fixed(r.Float64()-0.5)) / (1 << 24)
		}
		want := cascade(in, []section{c})
		m, err := newMachine(img)
		if err != nil {
			t.Fatal(err)
		}
		for i := range m.dm[1] { // as after power-on
			m.dm[1][i] = int32(r.Uint32())
		}
		for i, x := range in {
			m.io[audioInput], m.io[audioInput+1] = 0, 0
			m.io[uint16(audioInput+ch)] = fixed(x)
			if err := m.runFrame(); err != nil {
				t.Fatal(err)
			}
			got := float64(m.io[uint16(0xfcc0+ch)]) / (1 << 24)
			// State is kept at 24 fraction bits, so rounding accumulates.
			if math.Abs(got-want[i]/2) > 2e-5 {
				t.Fatalf("channel %d sample %d: got %g, want %g", ch, i, got, want[i]/2)
			}
		}
	}
}

func TestArithmetic(t *testing.T) {
	r := rand.New(rand.NewPCG(4, 4))
	for range 10000 {
		a, b := int64(r.Uint64()), int32(r.Uint32())
		p := new(big.Int).Mul(big.NewInt(a), big.NewInt(int64(b)))
		p.Rsh(p, 24)
		if want := new(big.Int).And(p, new(big.Int).SetUint64(math.MaxUint64)).Uint64(); uint64(mulWide(a, b)) != want {
			t.Fatalf("%d * %d", a, b)
		}
	}
}

func TestSimulatedInstructions(t *testing.T) {
	img := assembleString(t, `
	.equ A, 0x10
	.dm0 A, 0.25, -0.5, 3
	ld.a r0x21, [A]      ; x0 = 0.25
	ld.a r0x25, [0x11]   ; x1 = -0.5
	ld.a r0x29, [0x12]   ; x2 counts loops
	cmp x0, x1
	mov.gt x3, one
	mov.le x4, one
	test.lt
	nop
	else sub x5, x0, x1
	if sub x6, x0, x1
	abs x7, x1
	loopr 0x02, end
	add x0, x0, x0
end:	br 0xc2, 0`)
	m, err := newMachine(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.runFrame(); err != nil {
		t.Fatal(err)
	}
	var got []float64
	for _, i := range []int{0, 3, 4, 5, 6, 7} {
		got = append(got, float64(m.x[i])/one824)
	}
	if want := []float64{2, 1, 0, 0.75, 0, 0.5}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestHazards(t *testing.T) {
	for src, want := range map[string]int{
		"mul x0, m0, n0\nst.5 r0x0c, [a14+0x00].0":                         1,
		"mul x0, m0, n0\nnop\nst.5 r0x0c, [a14+0x00].0":                    0,
		"mul x0, m0, n0\nadd x1, x0, x0":                                   0,
		"mul x1, m0, n0\nst.5 r0x0c, [a14+0x00].0":                         0,
		"ldp.4 a1.0, [0]\nld.5 r0x0c, [a1+0x00].0":                         1,
		"move i0, x0.i\nld.5 r0x0c, [a1+0x80].0":                           1,
		"test.lt\nif nop":                                                  1,
		"li r0x283, 4\nloopr 0x00, e\nnop\ne: nop":                         1,
		"loop 2, e\nadd x1, x0, x0\nnop\nldp.0 a0.0, [0]\ne: nop":          0,
		"loop 2, e\nld.6 r0x00, [a0+0x00].0\nnop\nldp.0 a0.0, [0]\ne: nop": 1,
	} {
		if got := hazards(assembleString(t, src).program); len(got) != want {
			t.Errorf("%q: %v", src, got)
		}
	}
}

func TestSimulatorStopsAtUnknown(t *testing.T) {
	for _, src := range []string{"alu 0x600000", "op64 0x2000000b, 0x8000000", "br 0x33, 0", "ld.a r0x21, [0xdc99]",
		"nop", "l: loop 255, e\nloop 255, e\nloop 255, e\nnop\ne: br 0xc2, 0", "ld.5 r0x0c, [a0+0x80].0\nli r0x3c0, 0xffff"} {
		m, err := newMachine(assembleString(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.runFrame(); err == nil {
			t.Errorf("%q ran", src)
		}
	}
}

// Random programs may fail but must neither panic nor hang.
func TestSimulatorRandomPrograms(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	for range 20000 {
		img := &image{program: make([]uint32, 40)}
		for i := range img.program {
			w := r.Uint32() & 0x0fffffff
			switch r.IntN(4) {
			case 0:
				w &= 0xf0ffffff
			case 1:
				w = w&0x0fff0000 | uint32(r.IntN(44))
			case 2:
				if i+1 < len(img.program) {
					w |= 0xe0000000
				}
			}
			if i > 0 && isLong(img.program[i-1]) {
				w = 0x80000000 | r.Uint32()&0xfffffff
			}
			img.program[i] = w
		}
		m, err := newMachine(img)
		if err != nil {
			t.Fatal(err)
		}
		_ = m.runFrame()
		hazards(img.program)
	}
}

func TestDirectiveErrors(t *testing.T) {
	for _, src := range []string{".equ a", ".equ a, 1\n.equ a, 2", ".equ a, b", ".dm0 1", ".dm1 20480, 1", ".dm0 0, 128.0",
		"mul x8, m0, n0", "mulw y0, m1, n0", "mov.xx x0, x1", "mac x0=dot9.m0.n0", "mac x0=dot2.m1.n0", "mac n1:3=dm1[a0+0]", "move i8, x0.i"} {
		if _, err := assembleImage(strings.NewReader(src)); err == nil {
			t.Errorf("%q assembled", src)
		}
	}
}

func corpusPrograms(t *testing.T) [][]uint32 {
	dir := os.Getenv("SLOPIFY_DSP_CORPUS")
	if dir == "" {
		t.Skip("SLOPIFY_DSP_CORPUS is not set")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.prog.bin"))
	if err != nil || len(files) == 0 {
		t.Skip("no .prog.bin files")
	}
	var out [][]uint32
	for _, f := range files {
		w, _, err := load(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return out
}

// find returns the program holding the given words, and where they start.
func find(t *testing.T, programs [][]uint32, want ...uint32) ([]uint32, int) {
	t.Helper()
	for _, p := range programs {
		for i := range len(p) - len(want) {
			if slices.Equal(p[i:i+len(want)], want) {
				return slices.Clone(p), i
			}
		}
	}
	t.Skip("the corpus has no such filter")
	return nil, 0
}

func TestCorpusHazards(t *testing.T) {
	for i, p := range corpusPrograms(t) {
		if h := hazards(p); h != nil {
			t.Errorf("program %d: %d hazards, first %s", i, len(h), h[0])
		}
	}
}

// Published filter code must compute the difference equation its coefficients
// describe. Each test runs one filter block in place, one coefficient at a time.
func checkCascade(t *testing.T, prog []uint32, start, end, coefs, sections int, in, out int32) {
	t.Helper()
	const history, state = 100, 16000
	prog[end] = 0x02c20000
	for s := range sections {
		for c := range 5 {
			list := make([]section, sections)
			for i := range list {
				list[i][2] = 1
			}
			list[s][c] = 0.5
			impulse := []float64{1, 0, 0, 0, 0, 0, 0, 0}
			want := cascade(impulse, list)
			m, err := newMachine(&image{program: prog})
			if err != nil {
				t.Fatal(err)
			}
			for i, l := range list {
				for j, v := range l {
					m.dm[0][coefs+5*i+j] = fixed(v)
				}
			}
			m.frameStart = start
			for n, x := range impulse {
				m.a[14] = pointer{int32(history + n), history, 15000}
				m.a[12] = pointer{int32(state + 2*n), state, 4000}
				m.dm[1][m.address(14, in)] = fixed(x)
				if err := m.runFrame(); err != nil {
					t.Fatal(err)
				}
				if got := m.dm[1][m.address(14, out)]; got != fixed(want[n]) {
					t.Fatalf("section %d coefficient %d sample %d: got %d, want %d", s, c, n, got, fixed(want[n]))
				}
			}
		}
	}
}

func TestCorpusFilters(t *testing.T) {
	programs := corpusPrograms(t)
	offset := func(w uint32) int32 { return int32(w >> 4 & 255) }
	t.Run("single precision", func(t *testing.T) {
		p, i := find(t, programs, 0xf16c8001, 0x88000122, 0xfc6c8021, 0x81820423)
		start, end := i-6, i+slices.Index(p[i:], 0x00840119)+2
		checkCascade(t, p, start, end, int(p[i-3]&0xffff), int(p[i+4]>>16&255+1)*2,
			offset(p[i-2])+2, offset(p[end-1]))
	})
	t.Run("double precision", func(t *testing.T) {
		p, i := find(t, programs, 0xfd6a8000, 0x800000c3, 0xf8748003, 0x814041c5)
		start, end := i-6, i+slices.Index(p[i:], 0x00840119)+3
		out := offset(p[end-1])
		if isLong(p[end-1]) { // large programs need the long store
			out = int32(p[end-1]&3<<13|p[end]>>23&31<<8) + offset(p[end])
			end++
		}
		checkCascade(t, p, start, end, int(p[i-1]&0xffff), int(p[i+8]>>16&255+1)*2,
			int32(p[i-3]&0xffff)+2, out)
	})
	t.Run("FIR", func(t *testing.T) {
		p, i := find(t, programs, 0xfc7c8000, 0x80024904, 0xfc7c8002, 0x80024904)
		start, end := i-4, i+slices.Index(p[i:], 0x00840001)+1
		p[end] = 0x02c20000
		m, err := newMachine(&image{program: p})
		if err != nil {
			t.Fatal(err)
		}
		coefs, history := int(p[i-3]&0xffff), int(p[i-1]&0xffff)
		r := rand.New(rand.NewPCG(3, 3))
		var want int64
		for j := range 4 * (int(p[i+5]&0xfffffff) + 2) {
			c, x := int32(r.IntN(1<<20)-1<<19), int32(r.IntN(1<<24)-1<<23)
			m.dm[0][coefs+j], m.dm[1][history+j] = c, x
			want += int64(c) * int64(x) << 8
		}
		m.frameStart = start
		if err := m.runFrame(); err != nil {
			t.Fatal(err)
		}
		if m.x[0] != want {
			t.Fatalf("got %d, want %d", m.x[0], want)
		}
	})
}

// Copies whose source is in DM1, and pointers that step backwards.
func TestSimulatedCopies(t *testing.T) {
	img := assembleString(t, `
	li r0x300, 0x00000000
	li r0x283, 0x00000000
	ldi x0x6f, 0x0010
	ldi x0x7f, 0x0020
	nop
	mov.4 [0xfd84], dm1[a7]+4
	mov.4 dm0[a6]+4, dm1[0xfda0]
	adda a7, -1
	nop
	mac n0:1=dm0[a7]+-3
	nop
	mov.1 [0xfcc0], dm1[a7]+0
	br 0xc2, 0
	nop
	nop
	.dm0 0x20, 9, 9, 9, 9
	.dm1 0x20, 1, 2, 3, 4
`)
	m, err := newMachine(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.runFrame(); err != nil {
		t.Fatal(err)
	}
	if got := m.dm[0][0x10:0x14]; !slices.Equal(got, []int32{1, 2, 3, 4}) {
		t.Errorf("copied %v", got)
	}
	if m.a[6].pos != 0x14 || m.a[7].pos != 0x20 || m.io[0xfcc0] != 1 {
		t.Errorf("a6 %#x a7 %#x output %d", m.a[6].pos, m.a[7].pos, m.io[0xfcc0])
	}
}

func TestSimulatedLargeFrame(t *testing.T) {
	img := assembleString(t, `
	li r0x300, 0x00000000
	li r0x283, 0x00000000
	ldp.4 a14.0, [0x0010]
	ld.6 r0x00, [a14+0x01].0
	nop
	move a0, a14
	move a0.base, a14.base
	move a0.len, a14.len
	stl.6 r0x00, [a14+0x4d99].0
	st.6 r0x00, [a0+0x02].0
	br 0xc2, 0
	nop
	nop
	.dm0 0x10, 0x20, 0, 0, 0
	.dm1 0x21, 7
`)
	m, err := newMachine(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.runFrame(); err != nil {
		t.Fatal(err)
	}
	if m.dm[1][0x4db9] != 7 || m.dm[1][0x22] != 7 || m.a[0] != m.a[14] {
		t.Errorf("frame store %d, a0 store %d, a0 %+v", m.dm[1][0x4db9], m.dm[1][0x22], m.a[0])
	}
}

// Every published program must run with sound on all its inputs, using its own
// data memory where the corpus has it, without unknown instructions, stray
// pointers or more instructions than fit in a sample.
func TestCorpusPrograms(t *testing.T) {
	dir := os.Getenv("SLOPIFY_DSP_CORPUS")
	if dir == "" {
		t.Skip("SLOPIFY_DSP_CORPUS is not set")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.prog.bin"))
	samples := 480
	if v, err := strconv.Atoi(os.Getenv("SLOPIFY_DSP_SAMPLES")); err == nil {
		samples = v
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".prog.bin"), func(t *testing.T) {
			t.Parallel()
			img := &image{}
			var err error
			if img.program, _, err = load(f); err != nil {
				t.Fatal(err)
			}
			for b := range img.dm {
				if data, err := os.ReadFile(strings.Replace(f, ".prog.", fmt.Sprintf(".dm%d.", b), 1)); err == nil {
					for i := 0; i+4 <= len(data) && i/4 < dataWords; i += 4 {
						img.dm[b] = append(img.dm[b], binary.BigEndian.Uint32(data[i:]))
					}
				}
			}
			m, err := newMachine(img)
			if err != nil {
				t.Fatal(err)
			}
			r := rand.New(rand.NewPCG(9, 9))
			steps, peak := 0, map[uint16]float64{}
			for n := range samples {
				for a := uint16(0xfc00); a < 0xfc80; a++ {
					if m.io[a] = 0; n < samples/2 {
						m.io[a] = fixed(0.2 * (r.Float64() - 0.5))
					}
				}
				for a := uint16(0xf5a0); a < 0xf5a8; a++ {
					m.io[a] = 512 // potentiometers on the 10-bit auxiliary ADC, half way
				}
				if err := m.runFrame(); err != nil {
					t.Fatalf("sample %d: %v", n, err)
				}
				if n > 0 {
					steps = max(steps, m.steps)
				}
				for a := uint16(0xfc80); a < 0xfd00; a++ {
					if v := math.Abs(float64(m.io[a]) / (1 << 24)); v != 0 {
						peak[a] = max(peak[a], v)
					}
				}
			}
			for a, v := range peak {
				if v > 100 { // the largest stored gain is 31.6
					t.Errorf("output 0x%04x runs away: %.3g", a, v)
				}
			}
			// This program fades every table entry towards its target, 16 at a
			// time. The crossover filters right behind the table must survive.
			if strings.HasPrefix(filepath.Base(f), "76c0a7") {
				for a := 0x273; a < 0x282; a++ {
					if m.dm[1][a] != int32(img.dm[1][a]) {
						t.Errorf("filter coefficient DM1 0x%03x overwritten", a)
					}
				}
			}
			if steps > cyclesAt48k {
				t.Errorf("%d instructions in a sample", steps)
			}
			t.Logf("DM0 %d DM1 %d words, %d instructions, %d outputs, peaks %.3g", len(img.dm[0]), len(img.dm[1]), steps, len(peak), slices.Collect(maps.Values(peak)))
		})
	}
}

// Read from an ADAU1451: cmp with zero, then mov, for the values below. The two
// pairs of inequalities are easy to confuse; they differ only when equal.
func TestConditions(t *testing.T) {
	values := []int64{-1 << 56, -1, 0, 1, 1 << 56}
	for name, want := range map[string]string{
		"lt": "TTFFF", "le": "TTTFF", "gt": "FFFTT", "ge": "FFTTT", "eq": "FFTFF", "ne": "TTFTT",
	} {
		c, _ := indexOf(conditions[:], name)
		got := ""
		for _, v := range values {
			m := &machine{flag: [2]int64{v}}
			got += map[bool]string{true: "T", false: "F"}[m.condition(0, c)]
		}
		if got != want || c != map[string]uint32{"lt": 1, "le": 2, "gt": 3, "ge": 4, "eq": 5, "ne": 6}[name] {
			t.Errorf("%s (%d): %s, want %s", name, c, got, want)
		}
	}
}
