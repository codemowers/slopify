// slopify-dspc disassembles and assembles ADAU145x/146x SigmaDSP program memory.
// The instruction set is reverse-engineered and incomplete; see README.md.
// It works on files only and never talks to a DSP.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	usage = `Usage:
  slopify-dspc disasm [-o out.s] program.{xml,bin}
  slopify-dspc asm [-o out.bin] source.s
  slopify-dspc run [-skip] [-frames n] [-impulse addr=v,...] [-set addr=v,...]
               [-dm0 file.bin] [-dm1 file.bin] [-chip name] program.{s,bin}
  slopify-dspc image -o boot.bin -profile board.{xml,bin} [-chip name]
               [-dm0 file.bin] [-dm1 file.bin] [program.{s,bin}]
  slopify-dspc compile [-board beocreate] [-profile board.{xml,bin}] [-rate Hz]
               [-volume dB] [-mute] [-knob filter=min:max] [-crossover filters=min:max] [-output-delays] [-output-levels] [-balance] [-memory words]
               [-o out.{bin,s}] speaker.yml
  slopify-dspc verify file-or-directory...

disasm takes a SigmaStudio/HiFiBerry XML profile or raw big-endian program
memory. asm writes program memory, plus out.dm0.bin and out.dm1.bin when the
source sets data. run emulates a program and prints its audio outputs as CSV.
image writes a self-boot EEPROM image with the clock and routing settings of an
existing profile; without a program it keeps the profile's own. It only writes a
file. compile turns the filters, mixers and pipeline of a CamillaDSP configuration
into such an image and a list of its controls; without -o it only checks that
they fit. -chip is adau1450, adau1451 (default) or adau1452 and sets the data memory
size.
`
	maxInput      = 16 << 20
	programBase   = 0xc000
	registerSpace = 0xf000
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, usage)
			return
		}
		fmt.Fprintln(os.Stderr, "slopify-dspc:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("o", "", "output file")
	var opt runOptions
	var profile string
	if args[0] == "run" || args[0] == "image" {
		fs.StringVar(&opt.chip, "chip", "adau1451", "data memory size")
		fs.StringVar(&opt.dm[0], "dm0", "", "initial DM0")
		fs.StringVar(&opt.dm[1], "dm1", "", "initial DM1")
	}
	if args[0] == "image" || args[0] == "compile" {
		fs.StringVar(&profile, "profile", "", "profile with the board's settings")
	}
	var boardName string
	var copt compileOptions
	var rate int
	if args[0] == "compile" {
		fs.StringVar(&boardName, "board", "beocreate", "target board")
		fs.Float64Var(&copt.volume, "volume", -20, "starting volume in dB")
		fs.IntVar(&rate, "rate", 0, "sample rate of the DSP: 48000, 96000 or 192000 (default the profile's, or 48000)")
		fs.BoolVar(&copt.muted, "mute", false, "start muted")
		fs.BoolVar(&copt.delays, "output-delays", false, "make the delay of every output pair adjustable, up to what memory allows")
		fs.IntVar(&copt.memory, "memory", 0, "words in each data bank, if tested with \"slopify-dsp probe\" (default what the chip is sure to have)")
		fs.BoolVar(&copt.balance, "balance", false, "add a balance between left and right, which turns one down by up to 12 dB")
		fs.BoolVar(&copt.levels, "output-levels", false, "add a level of ±12 dB for each pair of outputs in use")
		fs.Func("crossover", "filters whose frequency can change together, or that can be off, as in low,high=40:80 (Hz)", func(v string) (err error) {
			copt.cross, err = parseCrossover(v)
			return err
		})
		fs.Func("knob", "filter whose gain can change while running, as in bass=-10:10 (dB); repeatable", func(v string) error {
			k, err := parseKnob(v)
			copt.knobs = append(copt.knobs, k)
			return err
		})
	}
	if args[0] == "run" {
		fs.IntVar(&opt.frames, "frames", 16, "samples to run")
		fs.StringVar(&opt.impulse, "impulse", "", "inputs set for the first sample only")
		fs.StringVar(&opt.set, "set", "", "values held for every sample")
		fs.BoolVar(&opt.skip, "skip", false, "skip and list instructions that are not understood")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "-h", "--help", "help":
		return flag.ErrHelp
	case "verify":
		return verify(stdout, fs.Args())
	case "image":
		if *out == "" || profile == "" || fs.NArg() > 1 || fs.NArg() == 0 && opt.dm != [2]string{} {
			return errors.New("image needs -o, -profile and at most one program")
		}
		data, err := makeBoot(os.Stderr, fs.Arg(0), profile, opt.chip, opt.dm)
		if err != nil {
			return err
		}
		return os.WriteFile(*out, data, 0o644)
	case "compile":
		if fs.NArg() != 1 {
			return errors.New("compile needs one configuration")
		}
		return compileFile(os.Stderr, fs.Arg(0), boardName, profile, *out, rate, copt)
	case "disasm", "asm", "run":
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%s needs one input file", args[0])
	}
	if args[0] == "run" {
		return emulate(stdout, fs.Arg(0), opt)
	}
	var buf bytes.Buffer
	if args[0] == "asm" {
		img, err := assembleFile(fs.Arg(0))
		if err != nil {
			return err
		}
		for bank, words := range img.dm {
			if len(words) == 0 {
				continue
			}
			if *out == "" {
				return errors.New("the source sets data memory; use -o")
			}
			name := fmt.Sprintf("%s.dm%d.bin", strings.TrimSuffix(*out, filepath.Ext(*out)), bank)
			if err := os.WriteFile(name, packWords(words), 0o644); err != nil {
				return err
			}
		}
		buf.Write(packWords(img.program))
	} else {
		words, names, err := load(fs.Arg(0))
		if err != nil {
			return err
		}
		c, err := disassemble(&buf, words, names)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, c)
	}
	if *out == "" {
		_, err := stdout.Write(buf.Bytes())
		return err
	}
	return os.WriteFile(*out, buf.Bytes(), 0o644)
}

func (c coverage) String() string {
	total := max(c.raw+c.shape+c.decoded, 1)
	return fmt.Sprintf("%d instructions: %.1f%% decoded, %.1f%% class only, %d unknown words",
		c.raw+c.shape+c.decoded, 100*float64(c.decoded)/float64(total), 100*float64(c.shape)/float64(total), c.raw)
}

// verify checks that disassembling and reassembling reproduces each program.
func verify(stdout io.Writer, paths []string) error {
	if len(paths) == 0 {
		return errors.New("verify needs files or directories")
	}
	var total coverage
	programs, failed := map[string]bool{}, 0
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return err
			}
			// Corpus directories also hold data memory, saved as .dm0/.dm1.bin.
			if path != root && !strings.HasSuffix(path, ".prog.bin") && filepath.Ext(path) != ".xml" {
				return nil
			}
			words, _, err := load(path)
			if errors.Is(err, errNoProgram) && path != root {
				return nil
			} else if err != nil {
				return err
			}
			key := fmt.Sprint(words)
			if programs[key] {
				return nil
			}
			programs[key] = true
			var src bytes.Buffer
			c, err := disassemble(&src, words, nil)
			if err != nil {
				return err
			}
			total.raw, total.shape, total.decoded = total.raw+c.raw, total.shape+c.shape, total.decoded+c.decoded
			got, err := assemble(&src)
			if err != nil || !slices.Equal(got, words) {
				failed++
				fmt.Fprintf(stdout, "FAIL %s: %v\n", path, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "%d unique programs, %d failed\n%s\n", len(programs), failed, total)
	if len(programs) == 0 {
		return errNoProgram
	}
	if failed > 0 {
		return errors.New("round trip failed")
	}
	return nil
}

func packWords(words []uint32) (b []byte) {
	for _, w := range words {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

func assembleFile(path string) (*image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := assembleImage(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, h := range hazards(img.program) {
		fmt.Fprintln(os.Stderr, "warning:", h)
	}
	return img, nil
}

type runOptions struct {
	frames       int
	skip         bool
	impulse, set string
	chip         string
	dm           [2]string
}

// settings parses "addr=value,...", where a decimal point means 8.24.
func settings(s string) (map[uint32]int32, error) {
	out := map[uint32]int32{}
	if s == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		a, v, ok := strings.Cut(part, "=")
		addr, err := number(a, 16)
		if !ok || err != nil {
			return nil, fmt.Errorf("%q is not addr=value", part)
		}
		var word uint32
		if strings.Contains(v, ".") {
			word, err = fixedPoint(v)
		} else {
			word, err = number(v, 32)
		}
		if err != nil {
			return nil, err
		}
		out[addr] = int32(word)
	}
	return out, nil
}

// loadImage reads a program, and data memory from the source or from files.
func loadImage(path string, dm [2]string) (*image, error) {
	img := &image{}
	var err error
	if strings.EqualFold(filepath.Ext(path), ".s") {
		img, err = assembleFile(path)
	} else {
		img.program, _, err = load(path)
	}
	if err != nil {
		return nil, err
	}
	for bank, name := range dm {
		if name != "" {
			words, _, err := load(name)
			if err != nil {
				return nil, err
			}
			if len(words) > dataWords {
				return nil, fmt.Errorf("%s: %d words do not fit in data memory", name, len(words))
			}
			img.setData(bank, 0, words)
		}
	}
	return img, nil
}

func emulate(stdout io.Writer, path string, opt runOptions) error {
	img, err := loadImage(path, opt.dm)
	if err != nil {
		return err
	}
	if err := img.fits(opt.chip); err != nil {
		return err
	}
	impulse, err := settings(opt.impulse)
	if err != nil {
		return err
	}
	set, err := settings(opt.set)
	if err != nil {
		return err
	}
	m, err := newMachine(img)
	if err != nil {
		return err
	}
	m.words, _ = chipWords(opt.chip)
	if opt.skip {
		m.skipped = map[string]int{}
	}
	var rows [][]int32
	used := map[uint16]bool{}
	peak := 0
	for frame := range opt.frames {
		for a, v := range impulse {
			if frame > 0 {
				v = 0
			}
			if err := m.write(0, a, v); err != nil {
				return err
			}
		}
		for a, v := range set {
			if err := m.write(0, a, v); err != nil {
				return err
			}
		}
		if err := m.runFrame(); err != nil {
			return fmt.Errorf("sample %d: %w", frame, err)
		}
		if frame > 0 { // the first includes startup code
			peak = max(peak, m.steps)
		}
		row := make([]int32, outputLast-outputFirst+1)
		for a := range row {
			v, written := m.io[uint16(outputFirst+a)]
			row[a] = v
			used[uint16(a)] = used[uint16(a)] || written
		}
		rows = append(rows, row)
	}
	for _, text := range slices.Sorted(maps.Keys(m.skipped)) {
		fmt.Fprintf(os.Stderr, "skipped %d: %s\n", m.skipped[text], text)
	}
	fmt.Fprint(stdout, "sample")
	for a := range outputLast - outputFirst + 1 {
		if used[uint16(a)] {
			fmt.Fprintf(stdout, ",0x%04x", outputFirst+a)
		}
	}
	fmt.Fprintln(stdout)
	for frame, row := range rows {
		fmt.Fprint(stdout, frame)
		for a, v := range row {
			if used[uint16(a)] {
				fmt.Fprintf(stdout, ",%.8f", float64(v)/(1<<24))
			}
		}
		fmt.Fprintln(stdout)
	}
	fmt.Fprintf(os.Stderr, "at most %d instructions per sample; the limit at 48 kHz is about %d\n", peak, cyclesAt48k)
	return nil
}

const outputFirst, outputLast = 0xfc80, 0xfcff

var errNoProgram = errors.New("no SigmaDSP program found")

func isXML(path string) bool { return strings.EqualFold(filepath.Ext(path), ".xml") }

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxInput+1))
	if err == nil && len(data) > maxInput {
		err = fmt.Errorf("%s: larger than %d bytes", path, maxInput)
	}
	return data, err
}

func load(path string) ([]uint32, map[int]string, error) {
	data, err := readFile(path)
	if err != nil {
		return nil, nil, err
	}
	var names map[int]string
	if isXML(path) {
		if data, names, err = parseXML(data); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if len(data) == 0 || len(data)%4 != 0 || len(data)/4 > maxProgramWords {
		return nil, nil, fmt.Errorf("%s: %d bytes is not a program memory image", path, len(data))
	}
	words := make([]uint32, len(data)/4)
	for i := range words {
		words[i] = binary.BigEndian.Uint32(data[4*i:])
	}
	return words, names, nil
}

type profileAction struct {
	Instr string `xml:"instr,attr"`
	Addr  string `xml:"addr,attr"`
	Name  string `xml:"ParamName,attr"`
	Data  string `xml:",chardata"`
}

func (a profileAction) bytes() ([]byte, error) {
	return hex.DecodeString(strings.Join(strings.Fields(a.Data), ""))
}

type profileXML struct {
	Actions     []profileAction `xml:"page>action"`
	RootActions []profileAction `xml:"action"`
	Metadata    []struct {
		Type string `xml:"type,attr"`
		Data string `xml:",chardata"`
	} `xml:"beometa>metadata"`
}

func (p *profileXML) actions() []profileAction { return append(p.RootActions, p.Actions...) }

func parseProfile(data []byte) (*profileXML, error) {
	doc := &profileXML{}
	if err := xml.Unmarshal(data, doc); err != nil {
		return nil, errors.Join(errNoProgram, err)
	}
	return doc, nil
}

// parseXML returns the running program and names for the addresses it uses.
func parseXML(data []byte) ([]byte, map[int]string, error) {
	doc, err := parseProfile(data)
	if err != nil {
		return nil, nil, err
	}
	var program []byte
	names := map[int]string{}
	for _, a := range doc.actions() {
		addr, err := strconv.Atoi(a.Addr)
		if err != nil || a.Instr != "writeXbytes" {
			continue
		}
		if addr == programBase {
			b, err := a.bytes()
			if err != nil {
				return nil, nil, fmt.Errorf("program data: %w", err)
			}
			// Self-boot profiles first download an EEPROM writer. The last
			// download is the program that runs.
			program = b
		} else if addr >= registerSpace {
			names[addr] = strings.TrimSuffix(strings.TrimPrefix(a.Name, "IC 1."), " Register")
		}
	}
	if program == nil {
		return nil, nil, errNoProgram
	}
	for _, m := range doc.Metadata {
		first, _, _ := strings.Cut(m.Data, "/")
		addr, err := strconv.ParseUint(strings.TrimSpace(first), 0, 16)
		// Skip numbers that are not addresses.
		if err != nil || m.Type == "sampleRate" || m.Type == "samplerate" || m.Type == "profileVersion" ||
			m.Type == "crossoverBands" {
			continue
		}
		names[int(addr)] = m.Type
	}
	return program, names, nil
}
