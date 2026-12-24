package main

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

const maxBootBytes = 1 << 18

// chips gives the words in each data bank. For the ADAU1450 and ADAU1451 the
// data sheet has two figures; these are the smaller ones.
var chips = map[string]int{"adau1450": 4096, "adau1451": 8192, "adau1452": 20480}

func chipWords(name string) (int, error) {
	n, ok := chips[strings.ToLower(name)]
	if !ok {
		return 0, fmt.Errorf("unknown chip %q; use adau1450, adau1451 or adau1452", name)
	}
	return n, nil
}

// parseBoot splits an image into the program with its data, and the rest: the
// header and register blocks, which belong to the board.
func parseBoot(data []byte) (*image, *selfboot.Image, error) {
	all, err := selfboot.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	img, board := &image{}, &selfboot.Image{Header: all.Header}
	for _, b := range all.Blocks {
		switch {
		case b.IsRegisters():
			board.Blocks = append(board.Blocks, b)
		case b.Memory < selfboot.Program && b.Addr+len(b.Words) <= dataWords:
			img.setData(b.Memory, b.Addr, b.Words)
		case b.Memory == selfboot.Program && b.Addr == 0 && img.program == nil:
			img.program = b.Words
		default:
			return nil, nil, fmt.Errorf("unexpected block: memory %d, address 0x%04x, %d words", b.Memory, b.Addr, len(b.Words))
		}
	}
	return img, board, nil
}

// buildBoot stores the data words the program defines, then the program and
// the board's registers. Other data memory is random after power-on.
func buildBoot(img *image, board *selfboot.Image) ([]byte, error) {
	if len(img.program) == 0 || len(board.Blocks) == 0 {
		return nil, errors.New("a self-boot image needs a program and register settings")
	}
	out := selfboot.Image{Header: board.Header}
	for bank := range img.dm {
		for at := 0; at < len(img.dm[bank]); at++ {
			start := at
			for at < len(img.dm[bank]) && img.defined[bank][at] {
				at++
			}
			if at > start {
				out.Blocks = append(out.Blocks, selfboot.Block{Memory: bank, Addr: start, Words: img.dm[bank][start:at]})
			}
		}
	}
	out.Blocks = append(out.Blocks, selfboot.Block{Memory: selfboot.Program, Words: img.program})
	out.Blocks = append(out.Blocks, board.Blocks...)
	return out.Bytes(), nil
}

var pageName = regexp.MustCompile(`Page_A(\d+)_S\d+_`)

// bootFromXML collects the EEPROM pages a SigmaStudio profile writes.
func bootFromXML(data []byte) ([]byte, error) {
	doc, err := parseProfile(data)
	if err != nil {
		return nil, err
	}
	var out []byte
	next := 0
	for _, a := range doc.actions() {
		m := pageName.FindStringSubmatch(a.Name)
		if m == nil {
			continue
		}
		at, err := strconv.Atoi(m[1])
		if err != nil || at != next {
			return nil, fmt.Errorf("EEPROM page at %s, expected %d", m[1], next)
		}
		page, err := a.bytes()
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next = len(out); next > maxBootBytes {
			return nil, errors.New("self-boot image is too large")
		}
	}
	if out == nil {
		return nil, errors.New("the profile has no self-boot image")
	}
	return out, nil
}

// fits reports data and direct addresses that are outside the chip's memory.
// Addresses computed while running are only checked by the emulator.
func (img *image) fits(chip string) error {
	limit, err := chipWords(chip)
	if err != nil {
		return err
	}
	if len(img.program) > 0x2000 {
		return fmt.Errorf("program has %d words, the %s holds %d", len(img.program), chip, 0x2000)
	}
	for bank, words := range img.dm {
		if len(words) > limit {
			return fmt.Errorf("DM%d data reaches word %d, the %s has %d", bank, len(words), chip, limit)
		}
	}
	for at := 0; at < len(img.program); {
		in := decode(img.program[at:])
		if a := in.addr; !strings.Contains(in.text, "ldi ") && (a >= limit && a < dm1Base || a >= dm1Base+limit && a < programBase) {
			return fmt.Errorf("0x%04x: %s is outside the data memory of the %s", at, in.text, chip)
		}
		at += in.size
	}
	return nil
}

// pulseRate is the core sample rate for each START_PULSE setting in use.
var pulseRate = map[uint16]int{2: 48000, 3: 96000, 4: 192000}

// makeBoot combines a program with the clock and routing settings of a profile.
func makeBoot(info io.Writer, path, profile, chip string, dm [2]string) ([]byte, error) {
	raw, err := readFile(profile)
	if err != nil {
		return nil, err
	}
	if isXML(profile) {
		if raw, err = bootFromXML(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", profile, err)
		}
	}
	img, set, err := parseBoot(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", profile, err)
	}
	if path != "" {
		if img, err = loadImage(path, dm); err != nil {
			return nil, err
		}
	}
	if err := img.fits(chip); err != nil {
		return nil, err
	}
	out, err := buildBoot(img, set)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(info, "%d bytes, %d program words; clocks and routing from %s\n", len(out), len(img.program), profile)
	rate, _ := set.Register(selfboot.StartPulse)
	if hz := pulseRate[rate]; hz != 0 {
		fmt.Fprintf(info, "the core runs at %d Hz; filter coefficients must match\n", hz)
	} else {
		fmt.Fprintf(info, "START_PULSE is %d: check the sample rate your filters need\n", rate)
	}
	return out, nil
}
