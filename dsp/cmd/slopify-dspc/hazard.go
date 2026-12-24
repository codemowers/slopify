package main

import "fmt"

// SigmaStudio's own output never uses these results in the very next
// instruction (README.md has the counts), so the hardware probably needs one
// instruction in between. The emulator does not model that delay.

type resource struct {
	kind string // "x", "a", "i", "count", "predicate", "flag" or "shift"
	n    uint32
}

// slowWrites lists results that need a gap; reads lists uses that are checked.
func slowWrites(w, lo uint32, long bool) (out []resource) {
	if long {
		h, l := w&0x3fffffff, lo&0xfffffff
		switch r := h >> 4 & 0xfff; {
		case h == 0 && l>>24 == 2:
			// Used by the next instruction in 16 places, so not listed.
		case h>>12 == 2 && r&^0x1c == 0x283:
			out = append(out, resource{"count", r >> 2 & 7})
		}
		return out
	}
	op, b, v := w>>24&15, w>>16&255, w&0xffffff
	switch {
	case op == 0 && v>>18 == 1:
		out = append(out, resource{"product", v >> 10 & 15})
	case op == 0 && v >= 0x21 && v <= 0x26:
		out = append(out, resource{"predicate", 0})
	case op == 0 && (v>>18 == 0x22 || v>>18 == 0x23):
		out = append(out, resource{"flag", 0})
	case op == 0 && v&0xfff878 == 0xd840:
		out = append(out, resource{"i", v & 7})
	case op == 4 && b == 0x18:
		out = append(out, resource{"i", 0})
	case op == 5 && b&0x5c == 0x0c:
		out = append(out, resource{"loaded", b>>5&1<<3 | b&3<<1 | v>>15&1})
	case op == 6 && b&0x60 == 0x20, op == 12 && b == 0x82:
		out = append(out, resource{"predicate", 0})
	case op == 8 && (b>>5 == 0 || b>>5 == 4):
		out = append(out, resource{"a", b >> 1 & 15})
	case op == 8 && b>>5 == 3:
		out = append(out, resource{"i", b >> 1 & 7})
	case op == 10 && b>>5&3 == 1 && b>>7 == 0:
		out = append(out, resource{"count", b >> 2 & 7})
	case op == 12 && b == 0x8a:
		out = append(out, resource{"shift", 0})
	}
	return out
}

func reads(w, lo uint32, long bool) (out []resource) {
	pred := w
	if long {
		pred = lo
	}
	if pred>>28&3 > 1 {
		out = append(out, resource{"predicate", 0})
	}
	if long {
		if op, ok := unpackMAC(w&0x3fffffff, lo&0xfffffff); ok {
			if op.add != 0 {
				out = append(out, resource{"product", op.addD + op.add&2<<2}, resource{"product", op.addS})
			}
			for _, a := range []*macAccess{op.l1, op.l2} {
				if a != nil {
					out = append(out, resource{"a", a.a})
					if a.off == 16 {
						out = append(out, resource{"i", 0})
					}
				}
			}
		}
		return out
	}
	op, b, v := w>>24&15, w>>16&255, w&0xffffff
	switch {
	case op == 0 && v>>18 == 1 && v>>8&3 == 1:
		out = append(out, resource{"product", v >> 4 & 15}, resource{"loaded", v >> 4 & 15})
	case op == 0 && v>>20 == 8 && v>>14&15 == 4:
		out = append(out, resource{"shift", 0})
	case op == 0 && v&0xfff878 == 0xd840:
		out = append(out, resource{"product", v >> 7 & 15})
	case op == 1:
		out = append(out, resource{"count", b})
	case op == 2 && b == 9:
		out = append(out, resource{"flag", 0})
	case op == 5 && b&0x4c == 0x4c:
		out = append(out, resource{"product", b>>5&1<<3 | b&3<<1 | v>>15&1})
	case op == 11 && b>>5&3 == 1:
		out = append(out, resource{"product", b>>7<<3 | b>>2&7})
	}
	if op >= 4 && op <= 7 {
		out = append(out, resource{"a", v & 15})
		if v>>4&0xf8 == 0x80 {
			out = append(out, resource{"i", v >> 4 & 7})
		}
	}
	return out
}

// hazards reports results used too early, following the fall-through path and
// each loop's jump back to its first instruction.
func hazards(prog []uint32) (out []string) {
	check := func(from, to int) {
		if to >= len(prog) {
			return
		}
		word := func(i int) (uint32, uint32, bool) {
			if isLong(prog[i]) && i+1 < len(prog) {
				return prog[i], prog[i+1], true
			}
			return prog[i], 0, false
		}
		for _, w := range slowWrites(word(from)) {
			for _, r := range reads(word(to)) {
				if w == r {
					out = append(out, fmt.Sprintf("0x%04x: %q uses the result of %q; put an instruction in between",
						to, decode(prog[to:]).text, decode(prog[from:]).text))
					return
				}
			}
		}
	}
	previous := -1
	type open struct{ start, end int }
	var loops []open
	for pc := 0; pc < len(prog); {
		for _, l := range loops {
			if l.end == pc && previous >= l.start {
				check(previous, l.start)
			}
		}
		if previous >= 0 {
			check(previous, pc)
		}
		in := decode(prog[pc:])
		if op := prog[pc] >> 24 & 15; in.size == 1 && prog[pc]>>30 == 0 && (op == 1 || op == 3) {
			loops = append(loops, open{pc + 1, in.target})
		}
		previous = pc
		pc += in.size
	}
	return out
}
