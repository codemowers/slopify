package main

import (
	"fmt"
	"strings"
)

// Arithmetic with bit 23 set has one layout: bits 23:20 group, 19:18 what is
// written, 17:14 function of the second operand, 13:12 operation, then the
// destination and both sources.

const (
	writeResult = 1 // register only
	writeFlags  = 2 // flags only; the destination's bank picks the X or Y flag
	writeBoth   = 3
)

type arith struct {
	logic, dual bool
	write       uint32
	op          uint32 // add, sub, copy, neg; or and, or, xor
	fn          operandFn
	shift       int
	d, a, b     uint32
}

type operandFn int

const (
	plain operandFn = iota
	absolute64
	shiftReg    // by the loaded shift register
	oneInt      // integer 1
	oneFixed    // 1.0
	complement1 // only seen as 1.0 minus the first operand
	shiftConst
)

var arithNames = [2][4]string{{"add", "sub", "copy", "neg"}, {"and", "or", "xor", ""}}

func unpackArith(w uint32) (o arith, ok bool) {
	group, code := w>>20&15, w>>14&15
	o = arith{write: w >> 18 & 3, op: w >> 12 & 3, d: w >> 8 & 15, a: w >> 4 & 15, b: w & 15}
	if w>>23&1 == 0 || o.write == 0 {
		return o, false
	}
	switch {
	case group >= 12:
		o.fn, o.shift = shiftConst, int(int32((group&3)<<4|code)<<26)>>26
	case code == 0:
		o.logic, o.dual = group == 9, group == 10
		if group == 11 || o.logic && o.op == 3 {
			return o, false
		}
	case group != 8:
		return o, false
	case code == 2:
		o.fn = absolute64
	case code == 4:
		o.fn = shiftReg
	case code == 6 && o.op < 2:
		o.fn = oneInt
	case code == 8 && o.op < 2:
		o.fn = oneFixed
	case code == 9 && o.op == 0:
		o.fn = complement1
	default:
		return o, false
	}
	// Unused fields must be clear for the text to hold every bit.
	if !o.logic && o.op >= 2 && o.a != 0 || o.fn == oneInt && o.b != 0 || o.fn == oneFixed && o.b != 0 ||
		o.fn == complement1 && o.b != 0 {
		return o, false
	}
	return o, true
}

func (o arith) pack() uint32 {
	group, code := uint32(8), uint32(0)
	switch o.fn {
	case plain:
		if o.logic {
			group = 9
		} else if o.dual {
			group = 10
		}
	case absolute64:
		code = 2
	case shiftReg:
		code = 4
	case oneInt:
		code = 6
	case oneFixed:
		code = 8
	case complement1:
		code = 9
	case shiftConst:
		s := uint32(o.shift)
		group, code = 12|s>>4&3, s&15
	}
	return group<<20 | o.write<<18 | code<<14 | o.op<<12 | o.d<<8 | o.a<<4 | o.b
}

var writeSuffix = map[uint32]string{writeResult: "", writeFlags: ".t", writeBoth: ".f"}

func (o arith) text() string {
	name := arithNames[0][o.op]
	if o.logic {
		name = arithNames[1][o.op]
	}
	if o.dual {
		name = "dual." + name
	}
	d, a, b := aluRegs[o.d], aluRegs[o.a], aluRegs[o.b]
	switch o.fn {
	case absolute64:
		b = "abs(" + b + ")"
	case shiftReg:
		b += "<<sh"
	case oneInt:
		b = "1"
	case oneFixed:
		b = "one"
	case complement1:
		return fmt.Sprintf("sub%s %s, one, %s", writeSuffix[o.write], d, a)
	case shiftConst:
		if o.shift < 0 {
			b = fmt.Sprintf("%s>>%d", b, -o.shift)
		} else {
			b = fmt.Sprintf("%s<<%d", b, o.shift)
		}
	}
	if o.write == writeFlags && o.op == 1 && o.d&7 == 0 && !o.logic && !o.dual {
		name = "cmp"
		if o.d == 8 {
			name = "cmp.y"
		}
		return fmt.Sprintf("%s %s, %s", name, a, b)
	}
	name += writeSuffix[o.write]
	if !o.logic && o.op >= 2 {
		return fmt.Sprintf("%s %s, %s", name, d, b)
	}
	return fmt.Sprintf("%s %s, %s, %s", name, d, a, b)
}

// parseArith reports known=false when name is not one of these operations.
func parseArith(name string, args []string) (w uint32, known bool, err error) {
	bad := fmt.Errorf("bad operands for %s: %s", name, strings.Join(args, ", "))
	o := arith{write: writeResult}
	switch name {
	case "cmp", "cmp.y":
		d := "x0"
		if name == "cmp.y" {
			d = "y0"
		}
		name, args = "sub.t", append([]string{d}, args...)
	case "abs": // shorthand
		if len(args) != 2 {
			return 0, true, bad
		}
		name, args = "copy", []string{args[0], "abs(" + args[1] + ")"}
	}
	if s, ok := strings.CutSuffix(name, ".t"); ok {
		name, o.write = s, writeFlags
	} else if s, ok := strings.CutSuffix(name, ".f"); ok {
		name, o.write = s, writeBoth
	}
	name, o.dual = strings.CutPrefix(name, "dual.")
	if n, ok := indexOf(arithNames[0][:], name); ok {
		o.op = n
	} else if n, ok := indexOf(arithNames[1][:], name); ok && !o.dual {
		o.op, o.logic = n, true
	} else {
		return 0, false, nil
	}
	unary := !o.logic && o.op >= 2
	if unary && len(args) != 2 || !unary && len(args) != 3 {
		return 0, true, bad
	}
	var ok bool
	if o.d, ok = indexOf(aluRegs[:], args[0]); !ok {
		return 0, true, bad
	}
	last := args[len(args)-1]
	if !unary {
		if args[1] == "one" && o.op == 1 && !o.logic {
			o.op, o.fn = 0, complement1
			if o.a, ok = indexOf(aluRegs[:], last); !ok || o.dual {
				return 0, true, bad
			}
			return o.pack(), true, nil
		}
		if o.a, ok = indexOf(aluRegs[:], args[1]); !ok {
			return 0, true, bad
		}
	}
	switch {
	case last == "one" && !unary:
		o.fn, last = oneFixed, "x0"
	case last == "1" && !unary:
		o.fn, last = oneInt, "x0"
	case strings.HasPrefix(last, "abs(") && strings.HasSuffix(last, ")"):
		o.fn, last = absolute64, last[4:len(last)-1]
	case strings.HasSuffix(last, "<<sh"):
		o.fn, last = shiftReg, strings.TrimSuffix(last, "<<sh")
	default:
		r, n, left := strings.Cut(last, "<<")
		if !left {
			if r, n, ok = strings.Cut(last, ">>"); !ok {
				break
			}
		}
		v, err := number(n, 6)
		if err != nil || left && v > 31 || !left && (v < 1 || v > 32) {
			return 0, true, bad
		}
		o.fn, o.shift, last = shiftConst, int(v), r
		if !left {
			o.shift = -o.shift
		}
	}
	if o.b, ok = indexOf(aluRegs[:], last); !ok || o.fn != plain && (o.logic || o.dual) {
		return 0, true, bad
	}
	return o.pack(), true, nil
}

func (m *machine) arith(o arith) {
	eval := func(d, a, b uint32) {
		x, y := m.x[a], m.x[b]
		switch o.fn {
		case absolute64:
			y = max(y, -y)
		case shiftReg:
			y = shift64(y, int(max(-64, min(64, m.shift))))
		case oneInt:
			y = 1 << 32
		case oneFixed:
			y = one824
		case complement1:
			x, y = one824, -x
		case shiftConst:
			y = shift64(y, o.shift)
		}
		var v int64
		switch {
		case o.logic:
			v = [3]int64{x & y, x | y, x ^ y}[o.op]
		default:
			v = [4]int64{x + y, x - y, y, -y}[o.op]
		}
		if o.write&writeFlags != 0 {
			m.flag[d>>3] = v
		}
		if o.write&writeResult != 0 {
			m.x[d] = v
		}
	}
	eval(o.d, o.a, o.b)
	if o.dual {
		eval(o.d^8, o.a^8, o.b^8)
	}
}

func shift64(v int64, n int) int64 {
	if n >= 0 {
		return v << uint(n)
	}
	return v >> uint(-n)
}

// Paired operations do one thing in the X bank and one in the Y bank.

func pairText(w uint32) string {
	r := func(bank string, n uint32) string { return fmt.Sprintf("%s%d", bank, n&7) }
	switch w >> 20 {
	case 1: // products
		srcX, srcY := "m", "m"
		if w>>18&3 == 3 {
			srcX, srcY = "x", "y"
		} else if w>>18&3 != 0 {
			return ""
		}
		return fmt.Sprintf("pair %s=%s*%s, %s=%s*%s", r("x", w>>15), r(srcX, w>>9), r("n", w>>12),
			r("y", w>>6), r(srcY, w), r("n", w>>3))
	case 3:
		one := func(half uint32, bank string) string {
			return fmt.Sprintf("%s=%s?%s", r(bank, half>>4), conditions[half>>7], aluRegs[half&15])
		}
		if c := w >> 17 & 7; c == 0 || c == 7 {
			return ""
		}
		if c := w >> 7 & 7; c == 0 || c == 7 {
			return ""
		}
		return "pair " + one(w>>10&0x3ff, "x") + ", " + one(w&0x3ff, "y")
	case 4, 5, 7:
		xb, yb, open, end := "x", "y", "", ""
		if w>>20 == 5 {
			open, end = "abs(", ")"
		} else if w>>20 == 7 {
			xb, yb = "y", "x"
		}
		sign := func(b uint32) string { return map[uint32]string{0: "+", 1: "-"}[b&1] }
		return fmt.Sprintf("pair %s=%s%s%s%s%s, %s=%s%s%s%s%s",
			r("x", w>>17), r("x", w>>10), sign(w>>16), open, r(xb, w>>13), end,
			r("y", w>>7), r("y", w), sign(w>>6), open, r(yb, w>>3), end)
	}
	return ""
}

func parsePair(args []string) (uint32, error) {
	bad := fmt.Errorf("bad pair operands: %s", strings.Join(args, ", "))
	if len(args) != 2 {
		return 0, bad
	}
	var d, first, second [2]string
	var kind string
	var sub [2]uint32
	for i, a := range args {
		l, r, ok := strings.Cut(a, "=")
		if !ok {
			return 0, bad
		}
		d[i] = l
		k := ""
		for _, sep := range []string{"*", "?", "+", "-"} {
			if x, y, ok := strings.Cut(r, sep); ok {
				k, first[i], second[i] = sep, x, y
				break
			}
		}
		if k == "-" {
			k, sub[i] = "+", 1
		}
		if s, ok := strings.CutPrefix(second[i], "abs("); ok && k == "+" {
			k, second[i] = "abs", strings.TrimSuffix(s, ")")
		}
		if k == "" || i == 1 && k != kind {
			return 0, bad
		}
		kind = k
	}
	reg := func(s string, bank byte) uint32 {
		if len(s) != 2 || s[0] != bank || s[1] < '0' || s[1] > '7' {
			return 99
		}
		return uint32(s[1] - '0')
	}
	dx, dy := reg(d[0], 'x'), reg(d[1], 'y')
	check := func(v ...uint32) bool {
		for _, n := range append(v, dx, dy) {
			if n > 7 {
				return false
			}
		}
		return true
	}
	switch kind {
	case "*":
		class, sx, sy := uint32(4), byte('m'), byte('m')
		if strings.HasPrefix(first[0], "x") {
			class, sx, sy = 7, 'x', 'y'
		}
		ax, bx, ay, by := reg(first[0], sx), reg(second[0], 'n'), reg(first[1], sy), reg(second[1], 'n')
		if !check(ax, bx, ay, by) {
			return 0, bad
		}
		return class<<18 | dx<<15 | bx<<12 | ax<<9 | dy<<6 | by<<3 | ay, nil
	case "?":
		cx, ok1 := indexOf(conditions[:], first[0])
		cy, ok2 := indexOf(conditions[:], first[1])
		sx, ok3 := indexOf(aluRegs[:], second[0])
		sy, ok4 := indexOf(aluRegs[:], second[1])
		if !ok1 || !ok2 || !ok3 || !ok4 || !check() {
			return 0, bad
		}
		return 3<<20 | cx<<17 | dx<<14 | sx<<10 | cy<<7 | dy<<4 | sy, nil
	default:
		group, xb, yb := uint32(4), byte('x'), byte('y')
		if kind == "abs" {
			group = 5
		} else if strings.HasPrefix(second[0], "y") {
			group, xb, yb = 7, 'y', 'x'
		}
		ax, bx, ay, by := reg(first[0], 'x'), reg(second[0], xb), reg(first[1], 'y'), reg(second[1], yb)
		if !check(ax, bx, ay, by) {
			return 0, bad
		}
		return group<<20 | dx<<17 | sub[0]<<16 | bx<<13 | ax<<10 | dy<<7 | sub[1]<<6 | by<<3 | ay, nil
	}
}

func (m *machine) pair(w uint32) error {
	x, r := m.x, m.mul
	f := func(n int) uint32 { return w >> n & 7 }
	switch w >> 20 {
	case 1:
		ax, ay := r[f(9)], r[f(0)]
		if w>>18&3 == 3 {
			ax, ay = int32(x[f(9)]>>32), int32(x[8+f(0)]>>32)
		} else if w>>18&3 != 0 {
			break
		}
		m.x[f(15)], m.x[8+f(6)] = mul(ax, r[8+f(12)]), mul(ay, r[8+f(3)])
		return nil
	case 3:
		if m.condition(0, f(17)) {
			m.x[f(14)] = x[w>>10&15]
		}
		if m.condition(1, f(7)) {
			m.x[8+f(4)] = x[w&15]
		}
		return nil
	case 4, 5, 7:
		bx, by := x[f(13)], x[8+f(3)]
		if w>>20 == 5 {
			bx, by = max(bx, -bx), max(by, -by)
		} else if w>>20 == 7 {
			bx, by = x[8+f(13)], x[f(3)]
		}
		if w>>16&1 == 1 {
			bx = -bx
		}
		if w>>6&1 == 1 {
			by = -by
		}
		m.x[f(17)], m.x[8+f(7)] = x[f(10)]+bx, x[8+f(0)]+by
		return nil
	}
	return unknown("alu 0x%06x", w)
}

// Register moves name both sides with 7-bit codes. ALU registers have three
// views: .h is the upper 32 bits, .l the lower 32 and the plain name all 64.
// The .h2, .i and .i2 spellings transfer the same upper bits; how they differ
// is not known. Pointers are aN, aN.base and aN.len.

func aluView(c uint32) string { // c is 0x28-0x7f
	reg := aluRegs[c>>4&1<<3|c&7]
	switch {
	case c>>5 == 1 && c>>3&1 == 1:
		return reg + ".h"
	case c>>5 == 2 && c>>3&1 == 0:
		return reg + ".i"
	case c>>5 == 2:
		return reg + ".l"
	case c>>5 == 3 && c>>3&1 == 0:
		return reg + ".i2"
	case c>>5 == 3:
		return reg
	}
	return ""
}

func pointerReg(c uint32) string {
	if c >= 0x30 {
		return ""
	}
	return fmt.Sprintf("a%d%s", c&15, [...]string{"", ".base", ".len"}[c>>4])
}

func moveText(w uint32) string {
	d, s := w>>7&127, w&127
	switch w >> 14 {
	case 2: // to an ALU register
		dst := aluView(d)
		src := aluView(s)
		if s < 0x08 {
			src = mulRegs[s]
		} else if s >= 0x10 && s < 0x18 {
			src = mulRegs[s-8]
		}
		if dst == "" || src == "" || strings.Contains(dst, ".i") {
			return ""
		}
		return "move " + dst + ", " + src
	case 3:
		if d >= 0x60 { // both banks at once
			if d&8 != 0 || s > 7 {
				return ""
			}
			to := fmt.Sprintf("x%d:y%d", d&7, d&7)
			if d >= 0x70 {
				to = fmt.Sprintf("m%d:n%d", d&7, d&7)
			}
			return fmt.Sprintf("move %s, x%d:y%d", to, s, s)
		}
		src := aluView(s)
		if d < 0x40 && s < 0x40 {
			// Among address registers, low codes are pointers, not .h views.
			src = pointerReg(s)
			if dst := pointerReg(d); dst != "" && src != "" {
				return "move " + dst + ", " + src
			}
			return ""
		}
		var dst string
		switch {
		case d < 0x10:
			dst = fmt.Sprintf("a%d", d)
		case d >= 0x30 && d < 0x38:
			dst = fmt.Sprintf("i%d", d&7)
		case d >= 0x38 && d < 0x40:
			dst = fmt.Sprintf("i%d.2", d&7)
		case d >= 0x40 && d < 0x48:
			dst = mulRegs[d&7]
		case d >= 0x50 && d < 0x58:
			dst = mulRegs[8+d&7]
		}
		if src == "" || dst == "" {
			return ""
		}
		return "move " + dst + ", " + src
	}
	return ""
}

// moveWords maps every move text to its encoding, so parsing cannot disagree.
var moveWords = func() map[string]uint32 {
	out := map[string]uint32{}
	for w := uint32(0x8000); w < 0x10000; w++ {
		if t := moveText(w); t != "" {
			if _, dup := out[t]; dup {
				panic("ambiguous move " + t)
			}
			out[t] = w
		}
	}
	return out
}()

func (m *machine) move(w uint32) {
	d, s := w>>7&127, w&127
	var v int64
	low := false
	reg := func(c uint32) *int64 { return &m.x[c>>4&1<<3|c&7] }
	switch {
	case w>>14 == 3 && d < 0x30 && s < 0x30:
		field := func(c uint32) *int32 {
			p := &m.a[c&15]
			return [...]*int32{&p.pos, &p.base, &p.length}[c>>4]
		}
		*field(d) = *field(s)
		return
	case w>>14 == 3 && d >= 0x60:
		a, b := m.x[s], m.x[s+8]
		if d >= 0x70 {
			m.mul[d&7], m.mul[8+d&7] = int32(a>>32), int32(b>>32)
			return
		}
		m.x[d&7], m.x[8+d&7] = a, b
		return
	case w>>14 == 2 && s < 0x08:
		v = int64(m.mul[s]) << 32
	case w>>14 == 2 && s < 0x18:
		v = int64(m.mul[s-8]) << 32
	case s>>5 == 2 && s>>3&1 == 1:
		v, low = int64(*reg(s))<<32, true
	default:
		v = *reg(s)
	}
	if w>>14 == 2 {
		r := reg(d)
		switch {
		case d>>5 == 3: // whole register
			if low {
				v = int64(uint64(v) >> 32)
			}
			*r = v
		case d>>5 == 1: // upper half only
			*r = v&^0xffffffff | *r&0xffffffff
		default: // lower half only
			*r = *r&^0xffffffff | int64(uint64(v)>>32)
		}
		return
	}
	hi := int32(v >> 32)
	switch {
	case d < 0x10:
		m.a[d].pos = hi
	case d < 0x40:
		m.i[d&7] = hi
	case d < 0x48:
		m.mul[d&7] = hi
	default:
		m.mul[8+d&7] = hi
	}
}
