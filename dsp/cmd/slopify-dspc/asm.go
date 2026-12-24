package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const maxProgramWords = 0x6000 // ADAU1466/1467; smaller parts have 0x2000

// dataWords is each data bank of an ADAU1452, per SigmaStudio build logs.
// Smaller parts are in chips.
const dataWords = 20480

type coverage struct{ raw, shape, decoded int } // instructions

func (c *coverage) add(t tier) {
	switch t {
	case tierRaw:
		c.raw++
	case tierShape:
		c.shape++
	default:
		c.decoded++
	}
}

// disassemble writes source that assemble turns back into the same words.
// names annotates data and register addresses and may be nil.
func disassemble(out io.Writer, words []uint32, names map[int]string) (coverage, error) {
	var c coverage
	var list []insn
	starts := map[int]bool{len(words): true}
	for i := 0; i < len(words); {
		starts[i] = true
		in := decode(words[i:])
		c.add(in.tier)
		list = append(list, in)
		i += in.size
	}
	labels := map[int]bool{}
	for _, in := range list {
		// A target inside a 64-bit instruction stays numeric.
		if in.target >= 0 && starts[in.target] {
			labels[in.target] = true
		}
	}
	w := bufio.NewWriter(out)
	addr := 0
	for _, in := range list {
		if labels[addr] {
			fmt.Fprintf(w, "L%04x:\n", addr)
		}
		text := in.text
		if in.target >= 0 {
			if labels[in.target] {
				text += fmt.Sprintf(", L%04x", in.target)
			} else {
				text += fmt.Sprintf(", 0x%04x", in.target)
			}
		}
		fmt.Fprintf(w, "\t%-40s ; %04x  %08x", text, addr, words[addr])
		if in.size == 2 {
			fmt.Fprintf(w, " %08x", words[addr+1])
		}
		if n := names[in.addr]; in.addr >= 0 && n != "" {
			fmt.Fprintf(w, "  %s", n)
		}
		fmt.Fprintln(w)
		addr += in.size
	}
	if labels[addr] {
		fmt.Fprintf(w, "L%04x:\n", addr)
	}
	return c, w.Flush()
}

// image is an assembled program with the initial data its directives set.
type image struct {
	program []uint32
	dm      [2][]uint32
	defined [2][]bool // which words of dm were given a value
}

func (img *image) setData(bank, at int, words []uint32) {
	if grow := at + len(words) - len(img.dm[bank]); grow > 0 {
		img.dm[bank] = append(img.dm[bank], make([]uint32, grow)...)
		img.defined[bank] = append(img.defined[bank], make([]bool, grow)...)
	}
	copy(img.dm[bank][at:], words)
	for i := range words {
		img.defined[bank][at+i] = true
	}
}

var (
	symbolPattern = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	// A decimal point makes an 8.24 fixed-point constant.
	fixedPattern = regexp.MustCompile(`(^|[\s,])(-?[0-9]+\.[0-9]+)\b`)
)

func fixedPoint(s string) (uint32, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	v := math.Round(f * (1 << 24))
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, fmt.Errorf("%s is outside the 8.24 range", s)
	}
	return uint32(int32(v)), nil
}

func assemble(in io.Reader) ([]uint32, error) {
	img, err := assembleImage(in)
	if err != nil {
		return nil, err
	}
	return img.program, nil
}

// directive handles .equ, .dm0 and .dm1.
func (img *image) directive(text string, symbols map[string]string) (bool, error) {
	name, args := splitStatement(text)
	switch name {
	case ".equ":
		if len(args) != 2 || !validLabel(args[0]) {
			return true, fmt.Errorf(".equ takes a name and a value")
		}
		if _, dup := symbols[args[0]]; dup {
			return true, fmt.Errorf("%q is already defined", args[0])
		}
		if _, err := number(args[1], 32); err != nil {
			return true, err
		}
		symbols[args[0]] = args[1]
	case ".dm0", ".dm1":
		if len(args) < 2 {
			return true, fmt.Errorf("%s takes an offset and values", name)
		}
		at, err := number(args[0], 16)
		if err != nil {
			return true, err
		}
		if int(at)+len(args)-1 > dataWords {
			return true, fmt.Errorf("%s has only %d words", name, dataWords)
		}
		words := make([]uint32, len(args)-1)
		for i, a := range args[1:] {
			v, err := number(a, 32)
			if err != nil {
				return true, err
			}
			words[i] = v
		}
		img.setData(int(name[3]-'0'), int(at), words)
	default:
		return false, nil
	}
	return true, nil
}

func assembleImage(in io.Reader) (*image, error) {
	img := &image{}
	symbols := map[string]string{}
	type stmt struct {
		line int
		text string
	}
	var stmts []stmt
	labels := map[string]uint32{}
	addr := 0
	sc := bufio.NewScanner(in)
	for n := 1; sc.Scan(); n++ {
		text, _, _ := strings.Cut(sc.Text(), ";")
		text = strings.TrimSpace(strings.ReplaceAll(text, "\t", " "))
		for {
			name, rest, ok := strings.Cut(text, ":")
			if !ok || !validLabel(name) {
				break
			}
			if _, dup := labels[name]; dup {
				return nil, fmt.Errorf("line %d: label %q is already defined", n, name)
			}
			labels[name] = uint32(addr)
			text = strings.TrimSpace(rest)
		}
		if text == "" {
			continue
		}
		var fixedErr error
		text = fixedPattern.ReplaceAllStringFunc(text, func(s string) string {
			i := strings.IndexAny(s, "-0123456789")
			v, err := fixedPoint(s[i:])
			fixedErr = errors.Join(fixedErr, err)
			return s[:i] + fmt.Sprintf("0x%08x", v)
		})
		if fixedErr != nil {
			return nil, fmt.Errorf("line %d: %w", n, fixedErr)
		}
		if len(symbols) > 0 {
			text = symbolPattern.ReplaceAllStringFunc(text, func(s string) string {
				if v, ok := symbols[s]; ok {
					return v
				}
				return s
			})
		}
		if ok, err := img.directive(text, symbols); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		} else if ok {
			continue
		}
		// Sizes never depend on label values, so one sizing pass is enough.
		w, err := encode(text, func(string) (uint32, error) { return 0, nil })
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		addr += len(w)
		if addr > maxProgramWords {
			return nil, fmt.Errorf("line %d: program exceeds %d words", n, maxProgramWords)
		}
		stmts = append(stmts, stmt{n, text})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	resolve := func(s string) (uint32, error) {
		if v, ok := labels[s]; ok {
			return v, nil
		}
		if validLabel(s) {
			return 0, fmt.Errorf("undefined label %q", s)
		}
		return number(s, 16)
	}
	words := make([]uint32, 0, addr)
	for _, s := range stmts {
		w, err := encode(s.text, resolve)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", s.line, err)
		}
		words = append(words, w...)
	}
	img.program = words
	return img, nil
}

func validLabel(s string) bool {
	for i, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return s != ""
}
