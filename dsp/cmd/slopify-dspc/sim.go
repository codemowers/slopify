package main

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
)

// machine emulates the instructions whose meaning has been worked out. It
// stops at anything else instead of guessing. It models one instruction at a
// time, so check hazards separately: results here appear without pipeline
// delay. Rounding, saturation and the sample rate converters are assumptions
// until compared with a board.
//
// ALU registers are 64-bit with 56 fraction bits, multiplier registers and
// memory are 32-bit 8.24.
type machine struct {
	prog  []uint32
	dm    [2][dataWords]int32
	words int // of each data bank that exist
	io    map[uint16]int32
	x     [16]int64 // x0-x7, y0-y7
	mul   [16]int32 // m0-m7, n0-n7
	a     [16]pointer
	i     [8]int32
	flag  [2]int64 // last flagged result of the X and Y bank
	p     bool     // predicate: else runs when true
	shift int32

	pending    func() // index load that lands one instruction later
	sampleWait bool
	frameStart int
	steps      int

	// skipped, when set, counts instructions passed over as not understood.
	skipped map[string]int
}

type pointer struct{ pos, base, length int32 }

const (
	one824          = 1 << 56 // 1.0 in an ALU register
	dm1Base         = 0x6000
	ioBase          = 0xf000
	maxSteps        = 200000
	frameEnd        = -1
	cyclesAt48k     = 6144 // instructions per 48 kHz sample at 294.912 MHz
	acceleratorBase = 0xfd00
	slewTarget      = 0xfd84
	slewReadback    = 0xfda0
	sampleVector    = 0xffc1
)

// romWord returns the constants in the read-only area. SigmaStudio code uses
// 0xdc00+2k as 2^k, 0xdc40+2k as -2^k and 0xdc80+2k as a mask of k+1 bits; the
// odd words between them are not known. 0xc000 holds one period of a sine.
func romWord(addr uint32) (int32, bool) {
	k := addr >> 1 & 31
	switch {
	case addr >= 0xc000 && addr < 0xc800:
		return int32(math.Round(math.Sin(2*math.Pi*float64(addr-0xc000)/2048) * (1 << 24))), true
	case addr >= 0xdcdc && addr <= 0xdce3:
		return 0, true
	case addr < 0xdc00 || addr >= 0xdcc0 || addr&1 == 1:
		return 0, false
	case addr < 0xdc40:
		return 1 << k, true
	case addr < 0xdc80:
		return -1 << k, true
	}
	return int32(2<<k - 1), true
}

func newMachine(img *image) (*machine, error) {
	m := &machine{prog: img.program, words: dataWords, io: map[uint16]int32{}}
	m.io[asrcLock] = 0xff // every input has a clock
	for b, words := range img.dm {
		if len(words) > dataWords {
			return nil, fmt.Errorf("DM%d has %d words, at most %d are supported", b, len(words), dataWords)
		}
		for i, v := range words {
			m.dm[b][i] = int32(v)
		}
	}
	return m, nil
}

var errUnknown = errors.New("not understood")

func unknown(format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), errUnknown)
}

func saturate(v int64) int32 { return int32(max(math.MinInt32, min(math.MaxInt32, v))) }

// mulWide is a*b>>24 for a 64-bit a, keeping the low 64 bits.
func mulWide(a int64, b int32) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(int64(b)))
	if a < 0 {
		hi -= uint64(int64(b))
	}
	if b < 0 {
		hi -= uint64(a)
	}
	return int64(hi<<40 | lo>>24)
}

func mul(a, b int32) int64 { return int64(a) * int64(b) << 8 }

func join(hi, lo int32) int64 { return int64(hi)<<32 | int64(uint32(lo)) }

// read uses the bank only for data memory; higher addresses are shared.
func (m *machine) read(bank, addr uint32) (int32, error) {
	switch {
	case addr < uint32(m.words):
		return m.dm[bank][addr], nil
	case addr >= dm1Base && addr < dm1Base+uint32(m.words):
		return m.dm[1][addr-dm1Base], nil
	case addr >= slewReadback && addr < slewReadback+4:
		return m.io[uint16(addr-slewReadback+slewTarget)], nil // ideal slew: already at its target
	case addr >= acceleratorBase && addr < slewTarget-4:
		return m.accelerator(addr)
	case addr >= ioBase && addr <= 0xffff:
		return m.io[uint16(addr)], nil
	}
	if v, ok := romWord(addr); ok {
		return v, nil
	}
	return 0, unknown("read of 0x%04x", addr)
}

func (m *machine) write(bank, addr uint32, v int32) error {
	switch {
	case addr < uint32(m.words):
		m.dm[bank][addr] = v
	case addr >= dm1Base && addr < dm1Base+uint32(m.words):
		m.dm[1][addr-dm1Base] = v
	case addr >= ioBase && addr <= 0xffff:
		m.io[uint16(addr)] = v
	default:
		return unknown("write to 0x%04x", addr)
	}
	return nil
}

// accelerator returns results of the function units. The base-2 logarithm
// takes a 32- or 64-bit fraction at 0xfd20, so 1.0 gives -8. The square root at
// 0xfd10 is an assumption: one program uses it, in its loudness control.
func (m *machine) accelerator(addr uint32) (int32, error) {
	switch addr {
	case 0xfd14:
		return toFixed(math.Sqrt(float64(max(0, m.io[0xfd10])) / (1 << 24))), nil
	case 0xfd28, 0xfd29, 0xfd2a:
		v := float64(max(0, join(m.io[0xfd20], m.io[0xfd21])))
		log := -64.0
		if v > 0 {
			log = math.Log2(v) - 64
		}
		whole := math.Floor(log)
		switch addr {
		case 0xfd28:
			return int32(whole), nil
		case 0xfd29:
			return toFixed(log - whole), nil
		}
		return toFixed(log), nil
	}
	return 0, unknown("read of 0x%04x", addr)
}

func toFixed(v float64) int32 { return int32(math.Round(v * (1 << 24))) }

func (m *machine) address(reg uint32, off int32) int32 {
	p := m.a[reg]
	if p.length <= 0 {
		return p.pos + off
	}
	o := (p.pos - p.base + off) % p.length
	if o < 0 {
		o += p.length
	}
	return p.base + o
}

// access moves consecutive words between v and memory through a pointer.
func (m *machine) access(bank, reg uint32, off int32, post bool, v []int32, store bool) error {
	start := off
	if post {
		start = 0
	}
	for j := range v {
		at := m.address(reg, start+int32(j))
		if bank == 0 && at >= 0 { // DM0 addresses continue into the registers
			var err error
			if store {
				err = m.write(0, uint32(at), v[j])
			} else {
				v[j], err = m.read(0, uint32(at))
			}
			if err != nil {
				return err
			}
			continue
		}
		if at < 0 || at >= int32(m.words) {
			return fmt.Errorf("a%d points outside DM%d: %d", reg, bank, at)
		}
		if store {
			m.dm[bank][at] = v[j]
		} else {
			v[j] = m.dm[bank][at]
		}
	}
	if post {
		m.a[reg].pos = m.address(reg, off)
	}
	return nil
}

// operand accesses memory through the common [aN...] operand field.
func (m *machine) operand(w uint32, v []int32, store bool) error {
	reg, raw, mode := w&15, w>>4&255, w>>12&7
	if mode&2 != 0 {
		return unknown("address mode %d", mode)
	}
	off := int32(raw)
	if raw == 0x80 {
		off = m.i[reg&7] // each pointer has its own index
	} else if raw&0xf8 == 0x80 {
		return unknown("index 0x%02x", raw)
	} else if raw&0x80 != 0 {
		off -= 256
	}
	return m.access(mode&1, reg, off, mode&4 != 0, v, store)
}

func (m *machine) condition(bank, c uint32) bool {
	f := m.flag[bank]
	return [8]bool{true, f < 0, f <= 0, f > 0, f >= 0, f == 0, f != 0, true}[c]
}

// runFrame runs until the program jumps back to wait for the next sample.
func (m *machine) runFrame() error {
	pc := m.frameStart
	m.steps = 0
	for pc != frameEnd {
		if pc >= len(m.prog) {
			return fmt.Errorf("ran past the program end at 0x%04x", pc)
		}
		next, err := m.step(pc)
		if err != nil {
			return err
		}
		pc = next
	}
	return nil
}

// loop repeats the instructions up to end, which is exclusive.
func (m *machine) loop(count int64, start, end int) (int, error) {
	if end <= start || end > len(m.prog) {
		return 0, fmt.Errorf("bad loop end 0x%04x", end)
	}
	for ; count > 0; count-- {
		for pc := start; pc != end; {
			if pc == frameEnd || pc >= len(m.prog) {
				return 0, errors.New("left a loop body")
			}
			var err error
			if pc, err = m.step(pc); err != nil {
				return 0, err
			}
		}
	}
	return end, nil
}

func (m *machine) step(pc int) (next int, err error) {
	m.steps++
	if m.steps > maxSteps {
		return 0, fmt.Errorf("frame exceeds %d instructions at 0x%04x", maxSteps, pc)
	}
	w := m.prog[pc]
	next = pc + 1
	var lo uint32
	long := isLong(w)
	if long {
		if next >= len(m.prog) || m.prog[next]>>30 != 2 {
			return 0, fmt.Errorf("0x%04x: truncated 64-bit instruction", pc)
		}
		lo = m.prog[next]
		next++
	} else if w>>30 != 0 {
		return 0, fmt.Errorf("0x%04x: not an instruction: %08x", pc, w)
	}
	if land := m.pending; land != nil {
		m.pending = nil
		defer land()
	}
	pred := w >> 28 & 3
	if long {
		pred = lo >> 28 & 3
	}
	if pred == 1 {
		return 0, fmt.Errorf("0x%04x: %w", pc, unknown("predicate 1"))
	}
	if pred == 2 && m.p || pred == 3 && !m.p {
		return next, nil
	}
	if long {
		err = m.long(w&0x3fffffff, lo&0xfffffff)
	} else {
		next, err = m.short(w&0xfffffff, next)
	}
	if err != nil && m.skipped != nil && errors.Is(err, errUnknown) {
		in := decode(m.prog[pc:])
		m.skipped[in.text]++
		return pc + in.size, nil
	}
	if err != nil {
		return 0, fmt.Errorf("0x%04x: %w", pc, err)
	}
	return next, nil
}

func (m *machine) short(w uint32, next int) (int, error) {
	op, b, imm := w>>24, w>>16&255, w&0xffff
	switch op {
	case 0:
		return next, m.alu(w)
	case 1:
		if b > 15 {
			return 0, unknown("loopr count 0x%02x", b)
		}
		return m.loop(m.x[b]>>32, next, int(imm))
	case 2:
		switch b {
		case 1:
			if m.sampleWait { // after sys 0x05: go back while there is no new sample
				m.sampleWait = false
				// The core resumes here for a sample: two instructions after this one in
				// all published programs.
				if at := m.io[sampleVector]; at != int32(next+1) {
					return 0, fmt.Errorf("0x%04x: samples start at 0x%04x, not 0x%04x", next-1, at, next+1)
				}
				m.frameStart = int(imm)
				return next, nil
			}
			return int(imm), nil
		case 9:
			if m.flag[0] == 0 {
				next = int(imm)
			}
			return next, nil
		case 0xc2:
			return frameEnd, nil
		}
		return 0, unknown("br 0x%02x", b)
	case 3:
		return m.loop(int64(b), next, int(imm))
	case 4:
		if b != 0x18 {
			return 0, unknown("op4 0x%06x", w&0xffffff)
		}
		var v [1]int32
		if err := m.operand(imm, v[:], false); err != nil {
			return 0, err
		}
		m.pending = func() { m.i[1] = v[0] }
		return next, nil
	case 5, 6:
		if b&0x80 != 0 {
			return 0, unknown("op%d 0x%06x", op, w&0xffffff)
		}
		return next, m.transfer(op, b&63, imm>>15, b&0x40 != 0, func(v []int32, store bool) error {
			return m.operand(imm, v, store)
		})
	case 8, 9:
		return next, m.pointerOp(op == 9, b, imm)
	case 7: // one word into each bank
		if b&0xbc != 4 {
			return 0, unknown("op7 0x%02x", b)
		}
		n := b&3<<1 | imm>>15
		v := []int32{saturate(m.x[n] >> 32), saturate(m.x[n+8] >> 32)}
		if err := m.operand(imm, v, b&0x40 != 0); err != nil || b&0x40 != 0 {
			return next, err
		}
		m.x[n], m.x[n+8] = int64(v[0])<<32, int64(v[1])<<32
		return next, nil
	}
	return next, m.absolute(op, b, imm)
}

// transfer is ld/st .5 (ALU registers) and .6 (multiplier registers).
func (m *machine) transfer(op, reg, half uint32, store bool, mem func([]int32, bool) error) error {
	var buf [4]int32
	if op == 5 {
		if reg&28 == 16 && store { // the low word on its own
			return mem([]int32{int32(m.x[reg>>5<<3|reg&3<<1|half])}, true)
		}
		if reg&12 != 12 {
			return unknown("register r0x%02x", reg)
		}
		r := &m.x[reg>>5<<3|reg&3<<1|half]
		if reg&16 != 0 {
			v := buf[:2]
			if store {
				v[0], v[1] = int32(*r>>32), int32(*r)
			}
			if err := mem(v, store); err != nil || store {
				return err
			}
			*r = join(v[0], v[1])
			return nil
		}
		v := buf[:1]
		if store {
			v[0] = saturate(*r >> 32)
		}
		if err := mem(v, store); err != nil || store {
			return err
		}
		*r = int64(v[0]) << 32
		return nil
	}
	if reg&32 != 0 {
		if store {
			return unknown("predicate store")
		}
		err := mem(buf[:1], false)
		m.p = buf[0] != 0
		return err
	}
	return m.multipliers(reg>>4, reg>>2&3+1, reg&3<<1|half, store, func(v []int32) error { return mem(v, store) })
}

// multipliers moves n words from bank m or n. The index counts groups of that
// size, with three words spaced like four.
func (m *machine) multipliers(bank, n, idx uint32, store bool, move func([]int32) error) error {
	step := [5]uint32{1: 1, 2: 2, 3: 4, 4: 4}[n]
	var regs []uint32
	switch {
	case n == 4 && idx == 2 && bank == 0:
		regs = []uint32{0, 1, 8, 9}
	case idx*step > 7:
		return unknown("multiplier register group %d of %d words", idx, n)
	default:
		for j := range n {
			regs = append(regs, bank<<3+idx*step+j)
		}
	}
	v := make([]int32, n)
	for j, r := range regs {
		v[j] = m.mul[r]
	}
	if err := move(v); err != nil || store {
		return err
	}
	for j, r := range regs {
		m.mul[r] = v[j]
	}
	return nil
}

func (m *machine) pointerOp(store bool, b, imm uint32) error {
	r := b >> 1 & 15
	var v [3]int32
	n := 1
	if b>>5 == 4 && !store {
		n = 3
	}
	if !store {
		for j := range n {
			var err error
			if v[j], err = m.read(b&1, imm+uint32(j)); err != nil {
				return err
			}
		}
	}
	switch kind := b >> 5; {
	case kind == 4 && store:
		// Hardware writes four words, with 0 in the last.
		for j, v := range []int32{m.a[r].pos, m.a[r].base, m.a[r].length, 0} {
			if err := m.write(b&1, imm+uint32(j), v); err != nil {
				return err
			}
		}
		return nil
	case kind == 1 && store && m.a[r].base == m.a[r].length:
		// One of these two, always both zero where it is used.
		return m.write(b&1, imm, m.a[r].base)
	case kind == 4, kind == 0 && !store:
		m.a[r] = pointer{v[0], v[1], v[2]}
		return nil
	case kind == 3 && !store && r < 8:
		m.pending = func() { m.i[r] = v[0] }
		return nil
	}
	return unknown("pointer access 0x%02x", b)
}

func (m *machine) absolute(op, b, addr uint32) error {
	store, bank := op&1 == 1, b>>1&1
	if op>>1 == 6 {
		bank = b & 1
	}
	move := func(v []int32) error {
		for j := range v {
			var err error
			if store {
				err = m.write(bank, addr+uint32(j), v[j])
			} else {
				v[j], err = m.read(bank, addr+uint32(j))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	var buf [4]int32
	switch op {
	case 10, 11:
		r := &m.x[b>>7<<3|b>>2&7]
		n := 1
		switch b >> 5 & 3 {
		case 1:
		case 3:
			n = 2
		case 2: // the low word on its own
			if store && b&1 == 0 {
				return move([]int32{int32(*r)})
			}
			fallthrough
		default:
			return unknown("register r0x%02x", b)
		}
		buf[0], buf[1] = int32(*r>>32), int32(*r)
		if err := move(buf[:n]); err != nil || store {
			return err
		}
		*r = join(buf[0], 0)
		if n == 2 {
			*r = join(buf[0], buf[1])
		}
	case 12, 13:
		if b&0x80 != 0 {
			switch {
			case b&^1 == 0x82 && !store:
				err := move(buf[:1])
				m.p = buf[0] != 0
				return err
			case b&^1 == 0x82: // stores the predicate, as metering code does
				if m.p {
					buf[0] = 1
				}
				return move(buf[:1])
			case b&^1 == 0x8a && !store:
				err := move(buf[:1])
				m.shift = buf[0]
				return err
			}
			return unknown("register r0x%02x", b)
		}
		return m.multipliers(b>>6, b>>4&3+1, b>>1&7, store, move)
	case 14, 15:
		if b&0xc1 != 1 {
			return unknown("register r0x%02x", b)
		}
		r := b >> 2 & 7
		if b&0x20 != 0 { // both whole registers
			v := []int32{int32(m.x[r] >> 32), int32(m.x[r]), int32(m.x[r+8] >> 32), int32(m.x[r+8])}
			if err := move(v); err != nil || store {
				return err
			}
			m.x[r], m.x[r+8] = join(v[0], v[1]), join(v[2], v[3])
			return nil
		}
		buf[0], buf[1] = int32(m.x[r]>>32), int32(m.x[r+8]>>32)
		if err := move(buf[:2]); err != nil || store {
			return err
		}
		m.x[r], m.x[r+8] = join(buf[0], 0), join(buf[1], 0)
	}
	return nil
}

func (m *machine) alu(w uint32) error {
	x := &m.x
	d, a, b := w>>10&15, w>>4&15, w&15
	switch {
	case w == 0, w == 2, w == 3:
		return nil // sys 2 and 3 have no known effect on data
	case w == 5:
		m.sampleWait = true
		return nil
	case w&^0xf == 0x20:
		m.p = m.condition(w>>3&1, w&7)
		return nil
	case w>>12 == 2 && w&0xff == 0x80:
		m.a[w>>8&15].pos = m.address(w>>8&15, m.i[w>>8&7])
		return nil
	case w>>12 == 2 && w&0xf8 != 0x80:
		m.a[w>>8&15].pos = m.address(w>>8&15, int32(int8(w)))
		return nil
	case w>>15 == 1 && moveText(w) != "":
		m.move(w)
		return nil
	case w>>16 == 4 && w>>14&3 == 1 && w>>8&3 == 1:
		x[d] = mul(int32(x[a]>>32), m.mul[b])
		return nil
	case w>>16 == 4 && w>>14&3 == 0 && w>>8&3 == 0:
		x[d] = mul(m.mul[a], m.mul[b])
		return nil
	case w>>16 == 4 && w>>14&3 == 1 && w>>8&3 == 0 && a&1 == 0:
		x[d] = mulWide(join(m.mul[a], m.mul[a+1]), m.mul[b])
		return nil
	case w>>16 == 5 && w>>8&3 == 0 && d < 8 && a < 8:
		x[d] = mul(int32(x[a]>>32), m.mul[b])
		x[d+8] = x[d]
		return nil
	case w>>16 == 6 && aluText(w) != "":
		n := w>>14&3 + 2
		last := int64(0)
		if w>>8&1 == 1 {
			n--
			last = mulWide(x[b], m.mul[8+n])
		}
		for j := range n {
			last += mul(m.mul[j], m.mul[8+j])
		}
		x[d] = last
		return nil
	case w>>18 == 8 && w&0x3f000 == 0:
		v := x[b]
		if w>>4&1 == 1 {
			switch b {
			case 0:
				v = 0
			case 8:
				v = one824
			default:
				return unknown("move constant %d", b)
			}
		}
		if m.condition(w>>11&1, w>>8&7) {
			x[w>>5&7|w>>8&8] = v
		}
		return nil
	case w>>23 == 1:
		if o, ok := unpackArith(w); ok {
			m.arith(o)
			return nil
		}
	case w>>20 != 0 && pairText(w) != "":
		return m.pair(w)
	}
	return unknown("alu 0x%06x", w)
}

func (m *machine) long(h, l uint32) error {
	switch {
	case h == 0 && l>>24 == 2: // ldi: the high digit names the new pointer
		d := m.a[l>>16&15]
		d.pos = int32(l & 0xffff)
		if d.length > 0 {
			d.pos = m.address(l>>16&15, int32(l&0xffff))
		}
		m.a[l>>20&15] = d
		return nil
	case h>>12 == 2 || h>>12 == 3:
		return m.immediate(h>>4&0xfff, int32(h<<28|l))
	case h>>29 == 1:
		return m.mac(h, l)
	case h>>28 == 1:
		return m.pairLoad(h, l)
	case h>>11 == 1:
		return m.copyMemory(h, l)
	case h&^0xb == 0x10:
		mode := l >> 12 & 7
		off := int32(h&3<<13 | l>>23&31<<8 | l>>4&255)
		if mode&2 != 0 {
			return unknown("address mode %d", mode)
		}
		return m.transfer(5+h>>3&1, l>>16&63, l>>15&1, l>>22&1 == 1, func(v []int32, store bool) error {
			return m.access(mode&1, l&15, off, mode&4 != 0, v, store)
		})
	}
	return unknown("op64 0x%08x, 0x%07x", h, l)
}

// copyMemory is the memory-to-memory move of one to four words. One side can
// be a DM0 or DM1 pointer.
func (m *machine) copyMemory(h, l uint32) error {
	v := make([]int32, h>>7&3+1)
	each := func(bank, at uint32, store bool) (err error) {
		for j := range v {
			if store {
				err = m.write(bank, at+uint32(j), v[j])
			} else {
				v[j], err = m.read(bank, at+uint32(j))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	pointer := func(bank uint32, store bool) error {
		return m.access(bank, l>>16&15, int32(l>>20&255), h&1 == 1, v, store)
	}
	switch kind := h >> 9 & 3; {
	case h&0x60 != 0:
	case kind == 0:
		if err := each(h>>4&1, l&0xffff, false); err != nil {
			return err
		}
		return each(0, h&15<<12|l>>16&0xfff, true)
	case kind == 1 && h&0xe == 0:
		if err := each(h>>4&1, l&0xffff, false); err != nil {
			return err
		}
		return pointer(0, true)
	case kind == 2 && h&0xe == 0:
		if err := pointer(h>>4&1, false); err != nil {
			return err
		}
		return each(0, l&0xffff, true)
	}
	return unknown("op64 0x%08x, 0x%07x", h, l)
}

func (m *machine) immediate(r uint32, v int32) error {
	switch {
	case r&^0x5c == 0x200:
		m.mul[r>>6&1<<3|r>>2&7] = v
	case r>>5 == 0x11: // 0x220-0x23f are only written during startup
	case r&^0x5c == 0x283:
		m.x[r>>6&1<<3|r>>2&7] = int64(v) << 32
	case r&^0x1c == 0x3c0:
		m.i[r>>2&7] = v
	case r == 0x300: // may be 64 KiB addresses, so not wrapped
		m.a[0].pos = v
	default:
		return unknown("li r0x%03x", r)
	}
	return nil
}

func (m *machine) mac(h, l uint32) error {
	op, ok := unpackMAC(h, l)
	if !ok {
		return unknown("op64 0x%08x, 0x%07x", h, l)
	}
	// Everything reads the registers as they were before the instruction.
	x, r := m.x, m.mul
	if op.add&1 != 0 {
		m.x[op.addD] = x[op.addD] + x[op.addS]
	}
	if op.add == 2 {
		m.x[op.addD+8] = x[op.addD+8] + x[op.addS]
	} else if op.add == 3 {
		m.x[op.addD+8] = x[op.addD+8] + x[op.addS+8]
	}
	dot := func(n uint32) (sum int64) {
		if op.last {
			n--
			sum = mulWide(x[op.t], r[8+(op.n+n)&7])
		}
		for j := range n {
			sum += mul(r[(op.m+j)&7], r[8+(op.n+j)&7])
		}
		return sum
	}
	switch op.kind {
	case "mul":
		m.x[op.dst] = mul(r[op.t], r[op.m])
	case "dualmul":
		m.x[op.dst] = mul(int32(x[op.m]>>32), r[8+op.t])
		m.x[op.dst+8] = mul(int32(x[op.m+8]>>32), r[8+op.t])
	case "dual2":
		m.x[op.dst] = mul(r[0], r[8+op.n]) + mul(r[1], r[9+op.n])
		m.x[op.dst+8] = mul(r[4], r[8+op.n]) + mul(r[5], r[9+op.n])
	case "dot8":
		m.x[op.dst] = dot(8)
	case "mulw":
		if op.last {
			m.x[op.dst] = mulWide(x[op.m], r[op.t])
		} else {
			m.x[op.dst] = mulWide(join(r[op.m], r[op.m&8|(op.m+1)&7]), r[op.t])
		}
	case "dot2":
		m.x[op.dst] = dot(2)
	case "dot3":
		m.x[op.dst] = dot(3)
	case "dot4":
		m.x[op.dst] = dot(4)
	case "dot3hi", "dot3hi.2": // the high words of two 64-bit values
		m.x[op.dst] = mul(r[op.m], r[8]) + mul(r[op.m+2], r[9]) + mulWide(x[op.t], r[10])
	case "wide2":
		second := join(r[op.m+2], r[op.m+3])
		if op.last {
			second = x[op.t]
		}
		m.x[op.dst] = mulWide(join(r[op.m], r[op.m+1]), r[8+op.n]) + mulWide(second, r[8+(op.n+1)&7])
	}
	for bank, a := range []*macAccess{op.l1, op.l2} {
		if a == nil {
			continue
		}
		off := int32(a.off)
		if a.off > 16 {
			off -= 32
		} else if a.off == 16 {
			off = m.i[a.a&7]
		}
		v := make([]int32, a.n)
		reg, ok := indexOf(mulRegs[:], a.reg)
		if a.store {
			reg, ok = indexOf(aluRegs[:], a.reg)
			if a.n == 1 {
				v[0] = saturate(x[reg] >> 32)
			} else {
				v[0], v[1] = int32(x[reg]>>32), int32(x[reg])
			}
		}
		if err := m.access(uint32(bank), a.a, off, a.post, v, a.store); err != nil {
			return err
		}
		if a.store || a.n == 0 {
			continue
		}
		if ok {
			copy(m.mul[reg:], v)
			continue
		}
		reg, _ = indexOf(aluRegs[:], a.reg)
		m.x[reg] = int64(v[0]) << 32
		if a.n == 2 {
			m.x[reg] = join(v[0], v[1])
		}
	}
	return nil
}

func (m *machine) pairLoad(h, l uint32) error {
	o, ok := unpackPairLoad(h, l)
	if !ok {
		return unknown("op64 0x%08x, 0x%07x", h, l)
	}
	if o.add {
		m.x[o.d] = m.x[o.r] + m.x[o.s]
	}
	for bank, p := range o.port {
		v := make([]int32, 0, 2)
		if p.load {
			v = v[:2]
		}
		if err := m.access(uint32(bank), p.a, int32(p.off), p.post, v, false); err != nil {
			return err
		}
		if p.load {
			m.x[p.reg], m.x[p.reg+8] = int64(v[0])<<32, int64(v[1])<<32
		}
	}
	return nil
}
