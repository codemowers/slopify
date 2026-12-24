// slopify-dsp loads ADAU145x programs into a DSP's RAM over SPI, for testing.
// It never writes the self-boot EEPROM: a reset or power cycle restores the
// program stored there.
package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

const usage = `Usage:
  slopify-dsp status                show clock, core and error registers
  slopify-dsp load boot.bin         run a self-boot image from RAM
  slopify-dsp read address [count]  print data memory (32-bit) or registers
  slopify-dsp write address value   change a word of data memory
  slopify-dsp probe                 test all data memory; stop "serve" first, the
                                    DSP then needs a new load
  slopify-dsp serve [options] boot.bin
                                    run an image, with volume, mute and tone
                                    controls on the sound card (serve -h)

Mute the amplifier and disconnect the speakers before load. Images come from
"slopify-dspc image". The EEPROM is never written; reset the DSP to undo a load.
SLOPIFY_DSP_DEVICE selects the SPI device (default /dev/spidev0.0).
`

const (
	dm1Base     = 0x6000
	programBase = 0xc000

	pllLock      = 0xf004
	hibernate    = 0xf400
	startCore    = 0xf402
	killCore     = 0xf403
	startAddress = 0xf404
	coreStatus   = 0xf405
	panicFlag    = 0xf427
	panicCode    = 0xf428
	softReset    = 0xf890

	// The memory of the ADAU1451 according to the smaller data sheet figure.
	bankWords    = 8192
	probeWords   = 20480 // the most of any chip in the family
	programWords = 8192
	burstWords   = 1000 // spidev accepts 4096 bytes at a time by default
)

// bus exchanges bytes with the DSP in one SPI transaction.
type bus interface {
	transfer(tx, rx []byte) error
}

type dsp struct {
	bus   bus
	sleep func(time.Duration)
}

func (d *dsp) write(addr int, data []byte) error {
	tx := append([]byte{0, byte(addr >> 8), byte(addr)}, data...)
	return d.bus.transfer(tx, make([]byte, len(tx)))
}

func (d *dsp) read(addr, n int) ([]byte, error) {
	tx, rx := make([]byte, 3+n), make([]byte, 3+n)
	tx[0], tx[1], tx[2] = 1, byte(addr>>8), byte(addr)
	err := d.bus.transfer(tx, rx)
	return rx[3:], err
}

func (d *dsp) setRegister(addr int, v uint16) error {
	return d.write(addr, []byte{byte(v >> 8), byte(v)})
}

func (d *dsp) register(addr int) (uint16, error) {
	b, err := d.read(addr, 2)
	return uint16(b[0])<<8 | uint16(b[1]), err
}

func (d *dsp) writeWords(addr int, words []uint32) error {
	for len(words) > 0 {
		n := min(len(words), burstWords)
		data := make([]byte, 0, 4*n)
		for _, w := range words[:n] {
			data = append(data, byte(w>>24), byte(w>>16), byte(w>>8), byte(w))
		}
		if err := d.write(addr, data); err != nil {
			return err
		}
		addr, words = addr+n, words[n:]
	}
	return nil
}

func (d *dsp) readWords(addr, count int) ([]uint32, error) {
	var out []uint32
	for count > 0 {
		n := min(count, burstWords)
		b, err := d.read(addr, 4*n)
		if err != nil {
			return nil, err
		}
		for ; len(b) > 0; b = b[4:] {
			out = append(out, uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]))
		}
		addr, count = addr+n, count-n
	}
	return out, nil
}

// connect selects the DSP's SPI mode, which takes three transactions after a
// reset, and checks that something answers with a locked clock.
func (d *dsp) connect() error {
	for range 3 {
		if _, err := d.register(pllLock); err != nil {
			return err
		}
	}
	lock, err := d.register(pllLock)
	if err != nil {
		return err
	}
	if lock != 1 {
		return fmt.Errorf("no DSP with a running clock (PLL_LOCK reads 0x%04x): it must first start from its EEPROM", lock)
	}
	return nil
}

func checkImage(m *selfboot.Image) error {
	program := false
	for _, b := range m.Blocks {
		end := b.Addr + len(b.Words)
		switch {
		case b.IsRegisters():
			if end > softReset {
				return fmt.Errorf("image sets register 0x%04x", end-1)
			}
		case b.Memory == selfboot.Program:
			if program || b.Addr != 0 || end > programWords {
				return errors.New("image needs one program that fits in program memory")
			}
			program = true
		case end > bankWords:
			return fmt.Errorf("DM%d data reaches word %d; the ADAU1451 has %d", b.Memory, end, bankWords)
		}
	}
	if !program {
		return errors.New("the image has no program")
	}
	return nil
}

// load follows the download sequence in HiFiBerry's published profiles, except
// for the PLL, which keeps the settings it started with. Memory is checked
// before the core starts; on any error the core stays stopped.
func (d *dsp) load(m *selfboot.Image) error {
	if err := checkImage(m); err != nil {
		return err
	}
	pulse, ok := m.Register(selfboot.StartPulse)
	if !ok {
		return errors.New("the image does not set START_PULSE")
	}
	if err := d.connect(); err != nil {
		return err
	}
	var err error
	set := func(addr int, v uint16) {
		if err == nil {
			err = d.setRegister(addr, v)
		}
	}
	err = d.stop()
	for _, b := range m.Blocks {
		if err != nil {
			return err
		}
		if b.IsRegisters() {
			for i, w := range b.Words {
				if a := b.Addr + i; a < hibernate || a > startAddress {
					set(a, uint16(w))
				}
			}
			continue
		}
		at := b.Addr + map[int]int{selfboot.DM1: dm1Base, selfboot.Program: programBase}[b.Memory]
		if err = d.writeWords(at, b.Words); err != nil {
			return err
		}
		got, err := d.readWords(at, len(b.Words))
		if err != nil {
			return err
		}
		for i, w := range b.Words {
			if got[i] != w {
				return fmt.Errorf("0x%04x reads 0x%08x after writing 0x%08x; the core is stopped", at+i, got[i], w)
			}
		}
	}
	set(killCore, 0)
	set(startAddress, 0)
	set(selfboot.StartPulse, pulse)
	set(startCore, 0)
	set(startCore, 1)
	d.sleep(10 * time.Millisecond)
	set(hibernate, 0)
	return err
}

// stop halts the core, so that its memory can be changed.
func (d *dsp) stop() error {
	if err := d.setRegister(hibernate, 1); err != nil {
		return err
	}
	d.sleep(255 * time.Millisecond)
	return errors.Join(d.setRegister(killCore, 0), d.setRegister(killCore, 1))
}

// probe finds how many words each data bank really has, by filling both and then
// reading them back, twice with opposite bits. This erases the program's data.
func (d *dsp) probe(out io.Writer) error {
	if err := d.connect(); err != nil {
		return err
	}
	if err := d.stop(); err != nil {
		return err
	}
	good := [2]int{probeWords, probeWords}
	for _, flip := range []uint32{0, math.MaxUint32} {
		pattern := func(bank int) []uint32 {
			w := make([]uint32, probeWords)
			for i := range w {
				w[i] = uint32(bank*dm1Base+i+1)*0x9e3779b1 ^ flip
			}
			return w
		}
		for bank := range good {
			if err := d.writeWords(bank*dm1Base, pattern(bank)); err != nil {
				return err
			}
		}
		for bank := range good {
			got, err := d.readWords(bank*dm1Base, probeWords)
			if err != nil {
				return err
			}
			for i, w := range pattern(bank) {
				if got[i] != w {
					good[bank] = min(good[bank], i)
					break
				}
			}
		}
	}
	fmt.Fprintf(out, "DM0: %d words work\nDM1: %d words work\n", good[0], good[1])
	fmt.Fprintln(out, "The DSP is stopped. Load a program to start it again.")
	return nil
}

func (d *dsp) status(out io.Writer) error {
	for _, r := range []struct {
		addr       int
		name, note string
	}{
		{pllLock, "PLL_LOCK", "1 = clock running"},
		{hibernate, "HIBERNATE", "1 = no new samples are processed"},
		{selfboot.StartPulse, "START_PULSE", "2 = 48 kHz, 3 = 96 kHz, 4 = 192 kHz"},
		{coreStatus, "CORE_STATUS", "1 = running, 3 = waiting for a sample"},
		{panicFlag, "PANIC_FLAG", "1 = the core reported an error"},
		{panicCode, "PANIC_CODE", ""},
	} {
		v, err := d.register(r.addr)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%-12s 0x%04x  %s\n", r.name, v, r.note)
	}
	return nil
}

func address(s string) (int, error) {
	v, err := strconv.ParseUint(s, 0, 16)
	if err != nil {
		return 0, fmt.Errorf("%q is not an address", s)
	}
	return int(v), nil
}

// inData reports whether n words from a are data memory.
func inData(a, n int) bool {
	return a+n <= bankWords || a >= dm1Base && a+n <= dm1Base+bankWords
}

func run(d *dsp, args []string, out io.Writer) error {
	bad := errors.New("wrong arguments\n" + strings.TrimSuffix(usage, "\n"))
	if len(args) == 0 {
		return bad
	}
	switch {
	case args[0] == "status" && len(args) == 1:
		if err := d.connect(); err != nil {
			return err
		}
		return d.status(out)
	case args[0] == "probe" && len(args) == 1:
		return d.probe(out)
	case args[0] == "load" && len(args) == 2:
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 1<<18))
		if err != nil {
			return err
		}
		m, err := selfboot.Parse(data)
		if err != nil {
			return err
		}
		if err := d.load(m); err != nil {
			return err
		}
		fmt.Fprintln(out, "Loaded to RAM and checked. A DSP reset restores the EEPROM program.")
		return d.status(out)
	case args[0] == "read" && (len(args) == 2 || len(args) == 3):
		at, err := address(args[1])
		if err != nil {
			return err
		}
		count := 1
		if len(args) == 3 {
			if count, err = strconv.Atoi(args[2]); err != nil || count < 1 || count > bankWords {
				return fmt.Errorf("count must be 1 to %d", bankWords)
			}
		}
		if err := d.connect(); err != nil {
			return err
		}
		if at >= selfboot.RegisterBase && at+count <= 0x10000 {
			for i := range count {
				v, err := d.register(at + i)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "0x%04x 0x%04x\n", at+i, v)
			}
			return nil
		}
		if !inData(at, count) {
			return errors.New("the address is not data memory or a register")
		}
		words, err := d.readWords(at, count)
		if err != nil {
			return err
		}
		for i, w := range words {
			fmt.Fprintf(out, "0x%04x 0x%08x %.8f\n", at+i, w, float64(int32(w))/(1<<24))
		}
		return nil
	case args[0] == "write" && len(args) == 3:
		at, err := address(args[1])
		if err != nil {
			return err
		}
		v, err := strconv.ParseUint(args[2], 0, 32)
		if err != nil {
			return fmt.Errorf("%q is not a 32-bit number", args[2])
		}
		if !inData(at, 1) {
			return errors.New("only data memory can be written")
		}
		if err := d.connect(); err != nil {
			return err
		}
		return d.writeWords(at, []uint32{uint32(v)})
	}
	return bad
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help") {
		fmt.Print(usage)
		return
	}
	path := os.Getenv("SLOPIFY_DSP_DEVICE")
	if path == "" {
		path = "/dev/spidev0.0"
	}
	dev, err := openSPI(path)
	if err == nil {
		d := &dsp{dev, time.Sleep}
		if len(os.Args) > 1 && os.Args[1] == "serve" {
			err = serve(d, os.Args[2:])
		} else {
			err = run(d, os.Args[1:], os.Stdout)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "slopify-dsp:", err)
		os.Exit(1)
	}
}
