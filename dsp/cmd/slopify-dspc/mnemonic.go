package main

import (
	"fmt"
	"strings"
)

// Readable forms for encodings whose meaning the emulator has reproduced.
// Decoding only uses a form when encoding it again gives the same bits, so
// anything else keeps its raw alu/op64 text.

var aluRegs = [16]string{"x0", "x1", "x2", "x3", "x4", "x5", "x6", "x7", "y0", "y1", "y2", "y3", "y4", "y5", "y6", "y7"}
var mulRegs = [16]string{"m0", "m1", "m2", "m3", "m4", "m5", "m6", "m7", "n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7"}

// Measured on an ADAU1451 with values around zero, see TestConditions.
var conditions = [8]string{"", "lt", "le", "gt", "ge", "eq", "ne", ""}

func indexOf(list []string, s string) (uint32, bool) {
	for i, v := range list {
		if v == s && s != "" {
			return uint32(i), true
		}
	}
	return 0, false
}

func aluText(v uint32) string {
	var text string
	a, b := v>>4&15, v&15
	d := aluRegs[v>>10&15]
	switch {
	case v>>23 == 1:
		if o, ok := unpackArith(v); ok {
			text = o.text()
		}
	case v>>20 >= 3 || v>>20 == 1:
		text = pairText(v)
	case v>>17 == 3: // two to four products of m and n
		text = fmt.Sprintf("dot%d %s", v>>14&3+2, d)
		if v>>8&3 == 1 {
			text += ", " + aluRegs[b]
		}
	case v>>16 == 5: // writes the product to both banks
		text = fmt.Sprintf("mul.both %s, %s, %s", d, aluRegs[a], mulRegs[b])
	case v>>16 == 4 && v>>8&3 == 1 && v>>14&3 == 1:
		text = fmt.Sprintf("mul %s, %s, %s", d, aluRegs[a], mulRegs[b])
	case v>>16 == 4 && v>>8&3 == 0 && v>>14&3 == 1:
		text = fmt.Sprintf("mulw %s, %s, %s", d, mulRegs[a], mulRegs[b])
	case v>>16 == 4:
		text = fmt.Sprintf("mul %s, %s, %s", d, mulRegs[a], mulRegs[b])
	case v>>18 == 8:
		c, dst := conditions[v>>8&7], aluRegs[v>>5&7|v>>8&8]
		src := aluRegs[b]
		if v>>4&1 == 1 {
			src = map[uint32]string{0: "zero", 8: "one"}[b]
		}
		text = fmt.Sprintf("mov.%s %s, %s", c, dst, src)
	case v>>8 == 0:
		text = "test." + conditions[v&7]
		if v>>3&1 == 1 {
			text = "test.y." + conditions[v&7]
		}
	case v>>15 == 1:
		text = moveText(v)
	case v>>12 == 2 && v&0x80 == 0:
		text = fmt.Sprintf("adda a%d, 0x%02x", v>>8&15, v&255)
	case v>>12 == 2 && v&0xff == 0x80:
		text = fmt.Sprintf("adda a%d, i%d", v>>8&15, v>>8&7)
	case v>>12 == 2 && v&0xf8 != 0x80:
		text = fmt.Sprintf("adda a%d, %d", v>>8&15, int8(v))
	}
	name, args := splitStatement(text)
	if w, known, err := aluWord(name, args); known && err == nil && w == v {
		return text
	}
	return ""
}

// aluWord encodes the forms written by aluText.
func aluWord(name string, args []string) (word uint32, known bool, err error) {
	bad := func() (uint32, bool, error) {
		return 0, true, fmt.Errorf("bad operands for %s: %s", name, strings.Join(args, ", "))
	}
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	if c, ok := strings.CutPrefix(name, "test."); ok {
		c, y := strings.CutPrefix(c, "y.")
		n, ok := indexOf(conditions[:], c)
		if !ok || len(args) != 0 {
			return bad()
		}
		if y {
			n |= 8
		}
		return 0x20 | n, true, nil
	}
	if c, ok := strings.CutPrefix(name, "mov."); ok {
		n, ok := indexOf(conditions[:], c)
		if !ok { // mov.1 to mov.4 are memory moves
			return 0, false, nil
		}
		d, ok := indexOf(aluRegs[:], arg(0))
		if !ok || len(args) != 2 {
			return bad()
		}
		w := 8<<18 | n<<8 | d&7<<5 | d&8<<8
		switch s := arg(1); s {
		case "zero":
			return w | 0x10, true, nil
		case "one":
			return w | 0x18, true, nil
		default:
			r, ok := indexOf(aluRegs[:], s)
			if !ok {
				return bad()
			}
			return w | r, true, nil
		}
	}
	switch name {
	case "mul", "mulw", "mul.both":
		d, ok := indexOf(aluRegs[:], arg(0))
		b, ok2 := indexOf(mulRegs[:], arg(2))
		if !ok || !ok2 || len(args) != 3 {
			return bad()
		}
		w := 1<<18 | d<<10 | b
		m, isM := indexOf(mulRegs[:], arg(1))
		x, isX := indexOf(aluRegs[:], arg(1))
		switch {
		case name == "mulw" && isM && m&1 == 0:
			return w | 1<<14 | m<<4, true, nil
		case name == "mul.both" && isX && d < 8 && x < 8:
			return w | 1<<16 | x<<4, true, nil
		case name == "mul" && isM:
			return w | m<<4, true, nil
		case name == "mul" && isX:
			return w | 1<<14 | 1<<8 | x<<4, true, nil
		}
		return bad()
	case "dot2", "dot3", "dot4":
		d, ok := indexOf(aluRegs[:], arg(0))
		if !ok || len(args) > 2 {
			return bad()
		}
		w := 6<<16 | uint32(name[3]-'2')<<14 | d<<10
		if len(args) == 2 {
			t, ok := indexOf(aluRegs[:], args[1])
			if !ok {
				return bad()
			}
			w |= 1<<8 | t
		}
		return w, true, nil
	case "pair":
		w, err := parsePair(args)
		return w, true, err
	case "move":
		w, ok := moveWords[text2(args)]
		if !ok {
			return bad()
		}
		return w, true, nil
	case "adda":
		p, ok := strings.CutPrefix(arg(0), "a")
		a, err := number(p, 4)
		if !ok || err != nil || len(args) != 2 {
			return bad()
		}
		if i, ok := strings.CutPrefix(arg(1), "i"); ok {
			n, err := number(i, 3)
			if err != nil || n != a&7 {
				return bad() // a pointer only has its own index
			}
			return 0x2080 | a<<8, true, nil
		}
		if s, ok := strings.CutPrefix(arg(1), "-"); ok {
			n, err := number(s, 7)
			if err != nil || n < 1 || n > 0x78 {
				return bad()
			}
			return 0x2000 | a<<8 | (0x100 - n), true, nil
		}
		n, err := number(arg(1), 7)
		if err != nil {
			return bad()
		}
		return 0x2000 | a<<8 | n, true, nil
	}
	return parseArith(name, args)
}

func text2(args []string) string { return "move " + strings.Join(args, ", ") }

func splitStatement(s string) (string, []string) {
	name, rest, _ := strings.Cut(s, " ")
	var args []string
	if rest = strings.TrimSpace(rest); rest != "" {
		for _, a := range strings.Split(rest, ",") {
			args = append(args, strings.TrimSpace(a))
		}
	}
	return name, args
}

// macOp is the unpacked 64-bit multiply-accumulate instruction: a sum of
// products, a register addition and two memory accesses, all in parallel.
type macOp struct {
	kind       string // "" for none
	m, n       uint32 // first multiplier registers, or operands of mul and mulw
	last       bool   // the ALU register t replaces the last m operand
	t          uint32
	dst        uint32
	add        uint32 // 0 none, 1 X bank, 2 Y bank, 3 both
	addD, addS uint32
	l1, l2     *macAccess
}

type macAccess struct {
	reg    string // first register, "" to only move the pointer
	n      uint32 // words loaded; for a store, 1 or 2
	store  bool
	field  uint32 // encoding, without the pointer
	a, off uint32 // off 16 is i0, 17-31 is -15 to -1
	post   bool
}

// Port 1 uses DM0 and has a direction bit; port 2 uses DM1.
var macPort1, macPort2 = func() (one, two []macAccess) {
	for bank := range uint32(2) {
		name := func(b string, i uint32) string { return fmt.Sprintf("%s%d", b, i) }
		mb, xb := []string{"m", "n"}[bank], []string{"x", "y"}[bank]
		for i := range uint32(8) {
			one = append(one, macAccess{reg: name(mb, i), n: 1, field: 1<<15 | (bank<<4|i<<1)<<16})
			if i%2 == 0 {
				one = append(one, macAccess{reg: name(mb, i), n: 2, field: 1<<15 | (0x20|bank<<3|i)<<16})
				two = append(two, macAccess{reg: name(mb, i), n: 2, field: (0x41 | bank<<4 | i<<1) << 22})
			}
			if i%4 == 0 {
				one = append(one, macAccess{reg: name(mb, i), n: 3, field: 1<<15 | (0x30|bank<<2|i>>1)<<16},
					macAccess{reg: name(mb, i), n: 4, field: 1<<15 | (0x38|bank<<2|i>>1)<<16})
				two = append(two, macAccess{reg: name(mb, i), n: 3, field: (0x61 | bank<<3 | i) << 22},
					macAccess{reg: name(mb, i), n: 4, field: (0x71 | bank<<3 | i) << 22})
			}
			two = append(two, macAccess{reg: name(mb, i), n: 1, field: (0x01 | bank<<5 | i<<2) << 22})
			for wide := range uint32(2) {
				one = append(one, macAccess{reg: name(xb, i), n: wide + 1, store: true, field: (bank<<5 | wide<<4 | i<<1 | 1) << 16})
				two = append(two, macAccess{reg: name(xb, i), n: wide + 1, store: true, field: (bank<<6 | wide<<5 | i<<2 | 2) << 22})
				one = append(one, macAccess{reg: name(xb, i), n: wide + 1, field: 1<<15 | (bank<<5|wide<<4|i<<1|1)<<16})
				two = append(two, macAccess{reg: name(xb, i), n: wide + 1, field: (bank<<6 | wide<<5 | i<<2 | 3) << 22})
			}
		}
	}
	return one, two
}()

const (
	port1Mask = 0x3f<<16 | 1<<15
	port2Mask = 0x7f << 22
)

func unpackPort(table []macAccess, field, ptr uint32) (*macAccess, bool) {
	var out macAccess
	if field == 0 {
		if ptr>>8 == 0 {
			return nil, ptr == 0
		}
	} else {
		found := false
		for _, e := range table {
			if e.field == field {
				out, found = e, true
			}
		}
		if !found {
			return nil, false
		}
	}
	out.a, out.off, out.post = ptr>>5&7, ptr&31, ptr>>8 == 1
	return &out, true
}

func (a *macAccess) pointer() uint32 {
	f := a.a<<5 | a.off
	if a.post {
		f |= 1 << 8
	}
	return f
}

// macKinds lists the known product selections: mode, bits 27:22 and 21:18.
func (op *macOp) unpackProducts(mode, l uint32) bool {
	k, p, q, t := l>>26&3, l>>24&3, l>>22&3, l>>18&15
	op.m, op.n, op.t, op.last = 2*p, 2*q, t, k&1 == 1
	switch {
	case mode == 0 && l>>18 == 0:
	case mode == 0 && k == 2:
		op.kind, op.last, op.m = "mul", false, l>>22&15
	case mode == 1 && k == 3 && p == 3 && q == 0:
		op.kind, op.m = "dot3hi", 0
	case mode == 3 && k == 2 && p == 2 && q == 2:
		op.kind, op.m, op.n, op.last = "dot3hi", 4, 0, true
	case mode == 3 && k == 2 && p == 3 && q == 2 && t < 8:
		op.kind, op.m, op.n, op.last, op.t = "dot3hi.2", 4, 0, true, t+8
	case mode == 3 && k == 2 && p == 0 && t == 0 && op.dst < 8:
		op.kind = "dual2"
	case mode == 3 && k == 3 && l>>22&15 < 8 && t < 8 && op.dst < 8:
		op.kind, op.m, op.n, op.last = "dualmul", l>>22&15, 0, false
	case mode == 2 && k == 0 && p == 3 && q == 3 && t == 0:
		op.kind, op.m, op.n = "dot8", 0, 0
	case mode == 1 && k < 2:
		op.kind = "dot2"
	case mode == 1 && p < 3 && q < 3:
		op.kind = "dot3"
	case mode == 2 && k < 2 && p == 0 && q == 0:
		op.kind = "dot4"
	case mode == 2 && k >= 2:
		op.kind, op.m, op.last = "mulw", l>>22&15, k == 3
	case mode == 3 && k < 2 && p < 2:
		op.kind, op.m = "wide2", 4*p
	default:
		return false
	}
	return true
}

func unpackMAC(h, l uint32) (op macOp, ok bool) {
	if h>>29&1 == 0 {
		return op, false
	}
	op.add, op.addD, op.addS, op.dst = h>>13&3, h>>10&7, h>>6&15, h>>2&15
	if !op.unpackProducts(h&3, l) || op.add == 3 && op.addS > 7 || op.add == 0 && op.addD|op.addS != 0 ||
		op.kind == "" && op.dst != 0 {
		return op, false
	}
	field1 := h & port1Mask
	if op.l1, ok = unpackPort(macPort1, field1, l&511); !ok {
		return op, false
	}
	if op.l2, ok = unpackPort(macPort2, h&port2Mask, l>>9&511); !ok {
		return op, false
	}
	h2, l2, err := op.pack()
	return op, err == nil && h2 == h && l2 == l
}

func (op *macOp) pack() (h, l uint32, err error) {
	h = 1 << 29
	last := uint32(0)
	if op.last {
		last = 1
	}
	mode, products := uint32(0), uint32(0)
	pq := func(k uint32) uint32 { return k<<8 | op.m/2<<6 | op.n/2<<4 }
	switch op.kind {
	case "":
	case "mul":
		products = 2<<8 | op.m<<4 | op.t
	case "dot2":
		mode, products = 1, pq(last)|op.t
	case "dot3":
		mode, products = 1, pq(2|last)|op.t
	case "dot3hi":
		mode, products = 1, 0x3c0|op.t
		if op.m == 4 {
			mode, products = 3, 0x2a0|op.t
		}
	case "dot3hi.2":
		mode, products = 3, 0x2e0|op.t&7
	case "dual2":
		mode, products = 3, 0x200|op.n/2<<4
	case "dualmul":
		mode, products = 3, 0x300|op.m<<4|op.t
	case "dot8":
		mode, products = 2, 0x0f0
	case "dot4":
		mode, products = 2, pq(last)|op.t
	case "mulw":
		mode, products = 2, (2|last)<<8|op.m<<4|op.t
	case "wide2":
		mode, products = 3, last<<8|op.m/4<<6|op.n/2<<4|op.t
	default:
		return 0, 0, fmt.Errorf("unknown mac operation %q", op.kind)
	}
	h |= mode | op.dst<<2 | op.add<<13 | op.addD<<10 | op.addS<<6
	l = products << 18
	if op.l1 != nil {
		h |= op.l1.field
		l |= op.l1.pointer()
	}
	if op.l2 != nil {
		h |= op.l2.field
		l |= op.l2.pointer() << 9
	}
	// Reject operands these fields cannot express.
	var back macOp
	back.dst = op.dst
	if !back.unpackProducts(mode, l) || back.kind != op.kind || back.m != op.m || back.n != op.n && op.kind != "mul" && op.kind != "mulw" ||
		op.kind != "" && (back.t != op.t || back.last != op.last) {
		return 0, 0, fmt.Errorf("no known encoding for this mac")
	}
	return h, l, nil
}

func (a *macAccess) address() string {
	off := fmt.Sprint(a.off)
	if a.off > 16 {
		off = fmt.Sprint(int(a.off) - 32)
	} else if a.off == 16 {
		off = fmt.Sprintf("i%d", a.a&7)
	}
	if a.post {
		return fmt.Sprintf("[a%d]+%s", a.a, off)
	}
	return fmt.Sprintf("[a%d+%s]", a.a, off)
}

func (a *macAccess) text(bank string) string {
	switch {
	case a.reg == "":
		return bank + a.address()
	case a.store && a.n == 2:
		return bank + a.address() + "=" + a.reg + ".wide"
	case a.store:
		return bank + a.address() + "=" + a.reg
	}
	return fmt.Sprintf("%s:%d=%s%s", a.reg, a.n, bank, a.address())
}

// text writes "mac x1=dot2.m2.n4, y0+=x1, n0:3=dm0[a6]+3, m0:4=dm1[a0+0]".
func (op *macOp) text() string {
	var p []string
	dst := aluRegs[op.dst]
	switch op.kind {
	case "":
		if op.dst != 0 {
			return ""
		}
	case "mul":
		p = append(p, fmt.Sprintf("%s=mul.%s.%s", dst, mulRegs[op.t], mulRegs[op.m]))
	case "mulw":
		a := mulRegs[op.m]
		if op.last {
			a = aluRegs[op.m]
		}
		p = append(p, fmt.Sprintf("%s=mulw.%s.%s", dst, a, mulRegs[op.t]))
	case "dualmul":
		p = append(p, fmt.Sprintf("x%d:y%d=mul.x%d:y%d.n%d", op.dst, op.dst, op.m, op.m, op.t))
	case "dual2":
		p = append(p, fmt.Sprintf("x%d:y%d=dot2.m0:m4.n%d", op.dst, op.dst, op.n))
	case "dot3hi.2":
		p = append(p, fmt.Sprintf("%s=dot3hi.2.y%d", dst, op.t-8))
	default:
		s := fmt.Sprintf("%s=%s.m%d.n%d", dst, op.kind, op.m, op.n)
		if op.last {
			s += "." + aluRegs[op.t]
		} else if op.t != 0 {
			return ""
		}
		p = append(p, s)
	}
	switch op.add {
	case 0:
		if op.addD|op.addS != 0 {
			return ""
		}
	case 3:
		if op.addS > 7 {
			return ""
		}
		p = append(p, fmt.Sprintf("x%d:y%d+=x%d:y%d", op.addD, op.addD, op.addS, op.addS))
	default:
		p = append(p, aluRegs[op.addD+op.add&2<<2]+"+="+aluRegs[op.addS])
	}
	if op.l1 != nil {
		p = append(p, op.l1.text("dm0"))
	}
	if op.l2 != nil {
		p = append(p, op.l2.text("dm1"))
	}
	if p == nil {
		return ""
	}
	return "mac " + strings.Join(p, ", ")
}

func parseMACPointer(s string, a *macAccess) error {
	bad := fmt.Errorf("bad mac address %q", s)
	body, ok := strings.CutPrefix(s, "[a")
	if !ok {
		return bad
	}
	reg, off, ok := strings.Cut(body, "]+")
	if a.post = ok; !ok {
		if body, ok = strings.CutSuffix(body, "]"); !ok {
			return bad
		}
		if reg, off, ok = strings.Cut(body, "+"); !ok {
			return bad
		}
	}
	var err error
	if a.a, err = number(reg, 3); err != nil {
		return bad
	}
	if off == fmt.Sprintf("i%d", a.a&7) {
		a.off = 16
	} else if i, ok := strings.CutPrefix(off, "-"); ok {
		n, err := number(i, 4)
		if err != nil || n < 1 {
			return bad
		}
		a.off = 32 - n
	} else if a.off, err = number(off, 4); err != nil {
		return bad
	}
	return nil
}

func parseMACAccess(bank, reg string, n uint32, store bool, address string) (*macAccess, error) {
	table := macPort1
	if bank == "dm1" {
		table = macPort2
	}
	a := &macAccess{}
	if reg != "" {
		found := false
		for _, e := range table {
			if e.reg == reg && e.n == n && e.store == store {
				*a, found = e, true
			}
		}
		if !found {
			return nil, fmt.Errorf("no known mac encoding for %s with %s", reg, bank)
		}
	}
	if err := parseMACPointer(address, a); err != nil {
		return nil, err
	}
	if reg == "" && !a.post {
		return nil, fmt.Errorf("%s%s does nothing", bank, address)
	}
	return a, nil
}

func (op *macOp) parseProducts(dst uint32, s string) bool {
	f := strings.Split(s, ".")
	if op.kind != "" || len(f) < 3 || f[0] == "" {
		return false
	}
	op.dst, op.kind = dst, f[0]
	var ok1, ok2 bool
	switch f[0] {
	case "mul":
		op.t, ok1 = indexOf(mulRegs[:], f[1])
		op.m, ok2 = indexOf(mulRegs[:], f[2])
		return ok1 && ok2 && len(f) == 3
	case "mulw":
		if op.m, ok1 = indexOf(mulRegs[:], f[1]); !ok1 {
			op.m, ok1 = indexOf(aluRegs[:], f[1])
			op.last = true
		}
		op.t, ok2 = indexOf(mulRegs[:], f[2])
		return ok1 && ok2 && len(f) == 3
	}
	op.m, ok1 = indexOf(mulRegs[:8], f[1])
	op.n, ok2 = indexOf(mulRegs[8:], f[2])
	if len(f) == 4 {
		op.t, op.last = indexOf(aluRegs[:], f[3])
		return ok1 && ok2 && op.last
	}
	return ok1 && ok2 && len(f) == 3 && op.m%2 == 0 && op.n%2 == 0
}

func reg0(s string) string {
	s, _, _ = strings.Cut(s, ":")
	return s
}

func parseMAC(args []string) (h, l uint32, err error) {
	var op macOp
	for _, arg := range args {
		bad := fmt.Errorf("bad mac operand %q", arg)
		if d, s, ok := strings.Cut(arg, "+="); ok {
			if op.add != 0 {
				return 0, 0, bad
			}
			dx, dy, both := strings.Cut(d, ":")
			sx, sy, both2 := strings.Cut(s, ":")
			d, ok1 := indexOf(aluRegs[:], dx)
			s, ok2 := indexOf(aluRegs[:], sx)
			if !ok1 || !ok2 || both != both2 {
				return 0, 0, bad
			}
			op.add, op.addD, op.addS = 1+d>>3, d&7, s
			if both {
				if d > 7 || s > 7 || dy != aluRegs[d+8] || sy != aluRegs[s+8] {
					return 0, 0, bad
				}
				op.add = 3
			}
			continue
		}
		left, right, hasValue := strings.Cut(arg, "=")
		var a *macAccess
		bank := ""
		if len(left) > 3 && (left[:3] == "dm0" || left[:3] == "dm1") {
			reg, wide := strings.CutSuffix(right, ".wide")
			n := uint32(1)
			if wide {
				n = 2
			}
			if hasValue && reg == "" {
				return 0, 0, bad
			}
			bank = left[:3]
			a, err = parseMACAccess(bank, reg, n, true, left[3:])
		} else if s, ok := strings.CutPrefix(right, "dot2.m0:m4.n"); ok {
			d, ok := indexOf(aluRegs[:8], reg0(left))
			n, err := number(s, 3)
			if !ok || err != nil || n&1 == 1 || op.kind != "" || left != fmt.Sprintf("x%d:y%d", d, d) {
				return 0, 0, bad
			}
			op.kind, op.dst, op.n = "dual2", d, n
			continue
		} else if s, ok := strings.CutPrefix(right, "dot3hi.2."); ok {
			d, ok := indexOf(aluRegs[:], left)
			t, ok2 := indexOf(aluRegs[:], s)
			if !ok || !ok2 || t < 8 || op.kind != "" {
				return 0, 0, bad
			}
			op.kind, op.dst, op.m, op.t, op.last = "dot3hi.2", d, 4, t, true
			continue
		} else if s, ok := strings.CutPrefix(right, "mul.x"); ok {
			for d := range uint32(8) {
				for a := range uint32(8) {
					for b := range uint32(8) {
						if op.kind == "" && left == fmt.Sprintf("x%d:y%d", d, d) && s == fmt.Sprintf("%d:y%d.n%d", a, a, b) {
							op.kind, op.dst, op.m, op.t = "dualmul", d, a, b
						}
					}
				}
			}
			if op.kind != "dualmul" {
				return 0, 0, bad
			}
			continue
		} else if reg, count, ok := strings.Cut(left, ":"); ok && len(right) > 3 {
			n, err2 := number(count, 3)
			if err2 != nil || reg == "" {
				return 0, 0, bad
			}
			bank = right[:3]
			if bank != "dm0" && bank != "dm1" {
				return 0, 0, bad
			}
			a, err = parseMACAccess(bank, reg, n, false, right[3:])
		} else {
			d, ok := indexOf(aluRegs[:], left)
			if !ok || !op.parseProducts(d, right) {
				return 0, 0, bad
			}
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		port := &op.l1
		if bank == "dm1" {
			port = &op.l2
		}
		if *port != nil {
			return 0, 0, bad
		}
		*port = a
	}
	return op.pack()
}

// memMoveText covers copies of one to four words between two absolute
// addresses, or between one and a pointer. Only the source can be in DM1.
func memMoveText(h, l uint32) (string, bool) {
	if h>>11 != 1 || h&0x60 != 0 {
		return "", false
	}
	n, abs := h>>7&3+1, fmt.Sprintf("[0x%04x]", l&0xffff)
	if h>>4&1 == 1 && h>>9&3 < 2 {
		abs = "dm1" + abs
	}
	at := fmt.Sprintf("dm%d[a%d+%d]", (h>>4)&(h>>10)&1, l>>16&15, l>>20&255)
	if h&1 == 1 {
		at = fmt.Sprintf("dm%d[a%d]+%d", (h>>4)&(h>>10)&1, l>>16&15, l>>20&255)
	}
	switch kind := h >> 9 & 3; {
	case kind == 0:
		return fmt.Sprintf("mov.%d [0x%04x], %s", n, h&15<<12|l>>16&0xfff, abs), true
	case kind == 1 && h&0xe == 0:
		return fmt.Sprintf("mov.%d %s, %s", n, at, abs), true
	case kind == 2 && h&0xe == 0:
		return fmt.Sprintf("mov.%d %s, %s", n, abs, at), true
	}
	return "", false
}

type movePointer struct{ bank, a, off, post uint32 }

func parseMovePointer(s string) (p movePointer, err error) {
	if n, _ := fmt.Sscanf(s, "dm%1d[a%d+%d]", &p.bank, &p.a, &p.off); n == 3 && s == fmt.Sprintf("dm%d[a%d+%d]", p.bank, p.a, p.off) {
	} else if n, _ := fmt.Sscanf(s, "dm%1d[a%d]+%d", &p.bank, &p.a, &p.off); n == 3 && s == fmt.Sprintf("dm%d[a%d]+%d", p.bank, p.a, p.off) {
		p.post = 1
	} else {
		return p, fmt.Errorf("bad pointer operand %q", s)
	}
	if p.bank > 1 || p.a > 15 || p.off > 255 {
		return p, fmt.Errorf("pointer operand %q is out of range", s)
	}
	return p, nil
}

// Two pointer accesses that load a register of each bank, or just move the
// pointer, with an optional addition. h and l are the 28 low bits of each word.
//
//	pld x4:y4=dm0[a0]+2, x6:y6=dm1[a3]+2
//	pld x7:y7=dm0[a1+6], x1=x1+x0
type pairLoad struct {
	port [2]struct {
		load   bool
		reg, a uint32
		off    uint32
		post   bool
	}
	add     bool
	d, r, s uint32
}

func unpackPairLoad(h, l uint32) (o pairLoad, ok bool) {
	if h>>28 != 1 {
		return o, false
	}
	for i, f := range []struct{ code, ptr uint32 }{{h&3<<4 | l>>24&15, h >> 8 & 1023}, {h >> 2 & 63, h >> 18 & 1023}} {
		p := &o.port[i]
		p.off, p.a, p.post = f.ptr&31, f.ptr>>5&15, f.ptr>>9 == 1
		if p.off > 15 {
			return o, false
		}
		if p.load = f.code != 0; p.load && f.code&0x23 != 3 {
			return o, false
		}
		p.reg = f.code >> 2 & 7
	}
	if add := l & 0xffffff; add != 0 { // seen once, as x1 = x1 + x0
		o.add, o.d, o.r, o.s = true, add>>17&7, add>>14&7, add>>11&7
	}
	h2, l2 := o.pack()
	return o, h2 == h && l2 == l && o.text() != ""
}

func (o pairLoad) pack() (h, l uint32) {
	h = 1 << 28
	var code, ptr [2]uint32
	for i, p := range o.port {
		if p.load {
			code[i] = p.reg<<2 | 3
		}
		ptr[i] = p.a<<5 | p.off
		if p.post {
			ptr[i] |= 1 << 9
		}
	}
	h |= ptr[1]<<18 | ptr[0]<<8 | code[1]<<2 | code[0]>>4
	l = code[0] & 15 << 24
	if o.add {
		l |= 1<<20 | o.d<<17 | o.r<<14 | o.s<<11
	}
	return h, l
}

func (o pairLoad) text() string {
	var out []string
	for i, p := range o.port {
		at := fmt.Sprintf("dm%d[a%d+%d]", i, p.a, p.off)
		if p.post {
			at = fmt.Sprintf("dm%d[a%d]+%d", i, p.a, p.off)
		}
		switch {
		case p.load:
			out = append(out, fmt.Sprintf("x%d:y%d=%s", p.reg, p.reg, at))
		case p.post:
			out = append(out, at)
		case p.a != 0 || p.off != 0:
			return ""
		}
	}
	if o.add {
		out = append(out, fmt.Sprintf("x%d=x%d+x%d", o.d, o.r, o.s))
	}
	if out == nil {
		return ""
	}
	return "pld " + strings.Join(out, ", ")
}

func parsePairLoad(args []string) (h, l uint32, err error) {
	var o pairLoad
	seen := map[int]bool{}
	for _, arg := range args {
		bad := fmt.Errorf("bad pld operand %q", arg)
		var d, a, b uint32
		if n, _ := fmt.Sscanf(arg, "x%1d=x%1d+x%1d", &d, &a, &b); n == 3 {
			if arg != fmt.Sprintf("x%d=x%d+x%d", d, a, b) || d|a|b > 7 || seen[2] {
				return 0, 0, bad
			}
			o.add, o.d, o.r, o.s, seen[2] = true, d, a, b, true
			continue
		}
		at, reg := arg, uint32(0)
		left, right, load := strings.Cut(arg, "=")
		if load {
			if n, _ := fmt.Sscanf(left, "x%1d:", &reg); n != 1 || reg > 7 || left != fmt.Sprintf("x%d:y%d", reg, reg) {
				return 0, 0, bad
			}
			at = right
		}
		var bank, off uint32
		post := false
		if n, _ := fmt.Sscanf(at, "dm%1d[a%d+%d]", &bank, &a, &off); n != 3 {
			if n, _ = fmt.Sscanf(at, "dm%1d[a%d]+%d", &bank, &a, &off); n != 3 {
				return 0, 0, bad
			}
			post = true
		}
		form := "dm%d[a%d+%d]"
		if post {
			form = "dm%d[a%d]+%d"
		}
		if at != fmt.Sprintf(form, bank, a, off) || bank > 1 || a > 15 || off > 15 || !load && !post || seen[int(bank)] {
			return 0, 0, bad
		}
		seen[int(bank)] = true
		p := &o.port[bank]
		p.load, p.reg, p.a, p.off, p.post = load, reg, a, off, post
	}
	if len(seen) == 0 {
		return 0, 0, fmt.Errorf("empty pld")
	}
	h, l = o.pack()
	return h, l, nil
}
