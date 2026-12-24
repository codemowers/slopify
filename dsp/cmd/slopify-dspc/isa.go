package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The ADAU145x/146x instruction set is undocumented. Encodings here were
// inferred from published SigmaStudio exports; README.md lists the evidence.
// Every bit appears in the text form, so unknown fields survive a round trip.

// tier says how much of an instruction is understood.
type tier int

const (
	tierRaw    tier = iota // not a valid instruction, emitted as .word
	tierShape              // length, predicate and operation class only
	tierDecode             // operation and operands identified
)

type insn struct {
	text   string // without label operand
	size   int    // words
	tier   tier
	target int // program address operand, or -1
	addr   int // data/register address operand, or -1
}

// Measured on an ADAU1451: after "test.lt", 3 runs when less and 2 when not.
var predicates = [4]string{"", "cond1 ", "else ", "if "}

// Loads are even operations, and the matching stores are odd.
var absolute = map[uint32]string{0xa: "ld.a", 0xb: "st.a", 0xc: "ld.c", 0xd: "st.c", 0xe: "ld.e", 0xf: "st.e"}

func isLong(w uint32) bool { return w>>30 == 3 }

func memOperand(w uint32) string { return memText(w, w>>4&255) }

func memText(w, off uint32) string {
	reg, mode, half := w&15, w>>12&7, w>>15&1
	var s string
	switch mode {
	case 1:
		s = fmt.Sprintf("[a%d+0x%02x]", reg, off)
	case 5:
		s = fmt.Sprintf("[a%d]+0x%02x", reg, off)
	default:
		s = fmt.Sprintf("[a%d:m%d:0x%02x]", reg, mode, off)
	}
	return s + "." + strconv.Itoa(int(half))
}

func parseMem(s string) (uint32, error) {
	w, off, err := parseMemOffset(s, 8)
	return w | off<<4, err
}

func parseMemOffset(s string, bits int) (word, offset uint32, err error) {
	bad := fmt.Errorf("bad memory operand %q", s)
	body, half, ok := cutLast(s, ".")
	if !ok || (half != "0" && half != "1") || !strings.HasPrefix(body, "[a") {
		return 0, 0, bad
	}
	var reg, off string
	mode := uint32(0)
	inner, post, ok := strings.Cut(body[2:], "]")
	if !ok {
		return 0, 0, bad
	}
	switch {
	case strings.HasPrefix(post, "+"):
		mode, reg, off = 5, inner, post[1:]
	case post != "":
		return 0, 0, bad
	case strings.Contains(inner, "+"):
		mode = 1
		reg, off, _ = strings.Cut(inner, "+")
	default:
		p := strings.Split(inner, ":")
		if len(p) != 3 || !strings.HasPrefix(p[1], "m") {
			return 0, 0, bad
		}
		m, err := number(p[1][1:], 3)
		if err != nil {
			return 0, 0, err
		}
		reg, mode, off = p[0], m, p[2]
	}
	r, err := number(reg, 4)
	if err != nil {
		return 0, 0, err
	}
	o, err := number(off, bits)
	if err != nil {
		return 0, 0, err
	}
	h, _ := number(half, 1)
	return h<<15 | mode<<12 | r, o, nil
}

func cutLast(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func number(s string, bits int) (uint32, error) {
	v, err := strconv.ParseUint(s, 0, bits)
	if err != nil {
		return 0, fmt.Errorf("%q is not a %d-bit number", s, bits)
	}
	return uint32(v), nil
}

// decode reads the instruction at the start of w, which must not be empty.
func decode(w []uint32) insn {
	in := insn{size: 1, tier: tierDecode, target: -1, addr: -1}
	set := func(pred uint32, format string, args ...any) insn {
		in.text = predicates[pred] + fmt.Sprintf(format, args...)
		return in
	}
	v := w[0]
	if isLong(v) && len(w) > 1 && w[1]>>30 == 2 {
		in.size = 2
		lo := w[1]
		pred, body := lo>>28&3, lo&0xfffffff
		switch {
		case v == 0xc0000000 && body>>24 == 2:
			in.addr = int(body & 0xffff)
			return set(pred, "ldi x0x%02x, 0x%04x", body>>16&255, body&0xffff)
		case v>>16 == 0xc000 && (v>>12&15 == 2 || v>>12&15 == 3):
			return set(pred, "li r0x%03x, 0x%08x", v>>4&0xfff, v<<28|body)
		}
		if op, ok := unpackMAC(v&0x3fffffff, body); ok {
			return set(pred, "%s", op.text())
		}
		if op, ok := unpackPairLoad(v&0x3fffffff, body); ok {
			return set(pred, "%s", op.text())
		}
		if text, ok := memMoveText(v&0x3fffffff, body); ok {
			return set(pred, "%s", text)
		}
		if h := v & 0x3fffffff; h&^0xb == 0x10 {
			// Long form of ld/st .5 and .6, with a 15-bit offset.
			name := "ldl"
			if body>>22&1 == 1 {
				name = "stl"
			}
			return set(pred, "%s.%d r0x%02x, %s", name, 5+h>>3&1, body>>16&63,
				memText(body, h&3<<13|body>>23&31<<8|body>>4&255))
		}
		in.tier = tierShape
		return set(pred, "op64 0x%08x, 0x%07x", v&0x3fffffff, body)
	}
	if v>>30 != 0 {
		in.tier = tierRaw
		in.text = fmt.Sprintf(".word 0x%08x", v)
		return in
	}
	pred, op, b, imm := v>>28&3, v>>24&15, v>>16&255, v&0xffff
	switch op {
	case 0:
		if v&0xffffff == 0 {
			return set(pred, "nop")
		}
		if text := aluText(v & 0xffffff); text != "" {
			return set(pred, "%s", text)
		}
		in.tier = tierShape
		if v&0xffff00 == 0 {
			return set(pred, "sys 0x%02x", v&255)
		}
		return set(pred, "alu 0x%06x", v&0xffffff)
	case 1:
		in.target = int(imm)
		return set(pred, "loopr 0x%02x", b)
	case 2:
		in.target = int(imm)
		return set(pred, "br 0x%02x", b)
	case 3:
		in.target = int(imm)
		return set(pred, "loop %d", b)
	case 4:
		if b == 0x18 && v>>15&1 == 1 {
			return set(pred, "ldx i1, %s", memOperand(v))
		}
	case 5, 6, 7:
		name := "ld"
		if b>>6&1 == 1 {
			name = "st"
		}
		// Bit 23 is always clear in the samples; bit 22 selects a store.
		if b>>7 == 0 {
			return set(pred, "%s.%d r0x%02x, %s", name, op, b&63, memOperand(v))
		}
	case 8, 9:
		name := "ldp"
		if op == 9 {
			name = "stp"
		}
		in.addr = int(imm)
		if b>>5 != 0 && b>>5 != 3 && b>>5 != 4 {
			in.tier = tierShape
		}
		return set(pred, "%s.%d a%d.%d, [0x%04x]", name, b>>5, b>>1&15, b&1, imm)
	case 10, 11, 12, 13, 14, 15:
		in.addr = int(imm)
		return set(pred, "%s r0x%02x, [0x%04x]", absolute[op], b, imm)
	}
	in.tier = tierShape
	return set(pred, "op%d 0x%06x", op, v&0xffffff)
}

// encode assembles one statement. labels resolves program addresses.
func encode(stmt string, label func(string) (uint32, error)) ([]uint32, error) {
	pred := uint32(0)
	for i := 1; i < 4; i++ {
		if strings.HasPrefix(stmt, predicates[i]) {
			pred, stmt = uint32(i)<<28, strings.TrimSpace(stmt[len(predicates[i]):])
			break
		}
	}
	name, args := splitStatement(stmt)
	var firstErr error
	fail := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	want := func(n int) bool {
		if len(args) != n {
			fail(fmt.Errorf("%s takes %d operands, got %d", name, n, len(args)))
		}
		return len(args) == n
	}
	num := func(i, bits int) uint32 {
		v, err := number(args[i], bits)
		if err != nil {
			fail(err)
		}
		return v
	}
	prefixed := func(i int, prefix string, bits int) uint32 {
		s, ok := strings.CutPrefix(args[i], prefix)
		if !ok {
			fail(fmt.Errorf("%q should start with %q", args[i], prefix))
			return 0
		}
		v, err := number(s, bits)
		if err != nil {
			fail(err)
		}
		return v
	}
	address := func(i int) uint32 {
		s, ok := strings.CutPrefix(args[i], "[")
		s, ok2 := strings.CutSuffix(s, "]")
		if !ok || !ok2 {
			fail(fmt.Errorf("%q is not an address operand", args[i]))
			return 0
		}
		v, err := number(s, 16)
		if err != nil {
			fail(err)
		}
		return v
	}
	mem := func(i int) uint32 {
		v, err := parseMem(args[i])
		if err != nil {
			fail(err)
		}
		return v
	}
	target := func(i int) uint32 {
		v, err := label(args[i])
		if err != nil {
			fail(err)
		}
		return v
	}
	one := func(op, body uint32) ([]uint32, error) { return []uint32{pred | op<<24 | body}, firstErr }
	two := func(hi, body uint32) ([]uint32, error) {
		return []uint32{3<<30 | hi, 2<<30 | pred | body}, firstErr
	}

	if w, known, err := aluWord(name, args); known {
		fail(err)
		return one(0, w)
	}
	switch name {
	case "mac":
		h, l, err := parseMAC(args)
		fail(err)
		return two(h, l)
	case "pld":
		h, l, err := parsePairLoad(args)
		fail(err)
		return two(h, l)
	case "mov.1", "mov.2", "mov.3", "mov.4":
		if want(2) {
			n := 0x800 | uint32(name[len(name)-1]-'1')<<7
			if p, err := parseMovePointer(args[1]); err == nil {
				return two(n|1<<10|p.bank<<4|p.post, p.off<<20|p.a<<16|address(0))
			}
			if s, ok := strings.CutPrefix(args[1], "dm1"); ok {
				args[1] = s
				n |= 0x10
			}
			if p, err := parseMovePointer(args[0]); err == nil {
				if p.bank == 1 {
					fail(fmt.Errorf("%s cannot write to DM1", name))
				}
				return two(n|1<<9|p.post, p.off<<20|p.a<<16|address(1))
			}
			dst, src := address(0), address(1)
			return two(n|dst>>12, dst&0xfff<<16|src)
		}
	case ".word":
		if pred != 0 {
			return nil, fmt.Errorf(".word takes no predicate")
		}
		if !want(1) {
			break
		}
		return []uint32{num(0, 32)}, firstErr
	case "nop":
		if want(0) {
			return one(0, 0)
		}
	case "sys", "alu", "op4":
		if want(1) {
			bits, op := 24, uint32(0)
			if name == "sys" {
				bits = 8
			} else if name == "op4" {
				op = 4
			}
			return one(op, num(0, bits))
		}
	case "op5", "op6", "op7":
		if want(1) {
			return one(uint32(name[2]-'0'), num(0, 24))
		}
	case "loopr", "br":
		if want(2) {
			op := uint32(1)
			if name == "br" {
				op = 2
			}
			return one(op, num(0, 8)<<16|target(1))
		}
	case "loop":
		if want(2) {
			n := num(0, 16)
			if n > 255 {
				fail(fmt.Errorf("loop count %d is outside 0-255", n))
				break
			}
			return one(3, n<<16|target(1))
		}
	case "ld.5", "ld.6", "ld.7", "st.5", "st.6", "st.7":
		if want(2) {
			store := uint32(0)
			if name[0] == 's' {
				store = 1 << 22
			}
			return one(uint32(name[3]-'0'), store|prefixed(0, "r", 6)<<16|mem(1))
		}
	case "ldx":
		if want(2) {
			if args[0] != "i1" || !strings.HasSuffix(args[1], ".1") {
				fail(errors.New("ldx is only known to load i1, from an address ending in .1"))
			}
			return one(4, 0x18<<16|mem(1))
		}
	case "ldl.5", "ldl.6", "stl.5", "stl.6":
		if want(2) {
			w, off, err := parseMemOffset(args[1], 15)
			fail(err)
			w |= off>>8&31<<23 | off&255<<4 | prefixed(0, "r", 6)<<16
			if name[0] == 's' {
				w |= 1 << 22
			}
			return two(off>>13|0x10|uint32(name[4]-'5')<<3, w)
		}
	case "li":
		if want(2) {
			reg, imm := prefixed(0, "r", 12), uint32(0)
			if validLabel(args[1]) {
				v, err := label(args[1])
				if err != nil {
					fail(err)
				}
				imm = v
			} else {
				imm = num(1, 32)
			}
			if firstErr == nil && reg>>8 != 2 && reg>>8 != 3 {
				fail(fmt.Errorf("li register 0x%03x is outside 0x200-0x3ff", reg))
			}
			return two(reg<<4|imm>>28, imm&0xfffffff)
		}
	case "ldi":
		if want(2) {
			return two(0, 2<<24|prefixed(0, "x", 8)<<16|num(1, 16))
		}
	case "op64":
		if want(2) {
			return two(num(0, 30), num(1, 28))
		}
	default:
		if kind, ok := strings.CutPrefix(name, "ldp."); ok {
			return encodePointer(8, kind, args, want, address, one, fail)
		}
		if kind, ok := strings.CutPrefix(name, "stp."); ok {
			return encodePointer(9, kind, args, want, address, one, fail)
		}
		for op, n := range absolute {
			if n == name && want(2) {
				return one(op, prefixed(0, "r", 8)<<16|address(1))
			}
		}
		fail(fmt.Errorf("unknown instruction %q", name))
	}
	return nil, firstErr
}

func encodePointer(op uint32, kind string, args []string, want func(int) bool, address func(int) uint32,
	one func(uint32, uint32) ([]uint32, error), fail func(error)) ([]uint32, error) {
	k, err := number(kind, 3)
	if err != nil {
		return nil, err
	}
	if !want(2) {
		return one(op, 0)
	}
	reg, bit, ok := strings.Cut(args[0], ".")
	if !ok || !strings.HasPrefix(reg, "a") {
		return nil, fmt.Errorf("bad pointer register %q", args[0])
	}
	r, err := number(reg[1:], 4)
	if err != nil {
		fail(err)
	}
	b, err := number(bit, 1)
	if err != nil {
		fail(err)
	}
	return one(op, (k<<5|r<<1|b)<<16|address(1))
}
