package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

// fakeDSP stores registers as 2 and memory as 4 bytes per address.
type fakeDSP struct {
	mem     map[int][]byte
	writes  []int
	corrupt int
	largest int
	reads   int
	// position is a word that counts while the program runs.
	position int
	stuck    bool
}

func (f *fakeDSP) transfer(tx, rx []byte) error {
	f.largest = max(f.largest, len(tx))
	at, size := int(tx[1])<<8|int(tx[2]), 4
	if at >= 0xf000 {
		size = 2
	}
	for i := 3; i < len(tx); i += size {
		if tx[0] == 0 {
			f.mem[at] = bytes.Clone(tx[i : i+size])
			f.writes = append(f.writes, at)
			if at == f.corrupt {
				f.mem[at][0] ^= 1
			}
		} else {
			if at == f.position && !f.stuck {
				f.mem[at] = []byte{0, 0, 0, f.next()}
			}
			copy(rx[i:], f.mem[at])
		}
		at++
	}
	return nil
}

func (f *fakeDSP) next() byte { f.reads++; return byte(f.reads) }

func fixture() (*dsp, *fakeDSP, *selfboot.Image) {
	f := &fakeDSP{position: -1, mem: map[int][]byte{pllLock: {0, 1}}}
	program := make([]uint32, 2500)
	for i := range program {
		program[i] = uint32(i) * 0x01000193
	}
	m := &selfboot.Image{Header: [16]byte{0xaa, 0, 0, 16}, Blocks: []selfboot.Block{
		{Memory: selfboot.DM0, Addr: 0x10, Words: []uint32{7, 8}},
		{Memory: selfboot.DM1, Addr: 0, Words: []uint32{9}},
		{Memory: selfboot.Program, Words: program},
		{Addr: 0xf100, Words: []uint32{1, 0x41}},
		{Addr: selfboot.StartPulse, Words: []uint32{3, 1, 0, 0}},
	}}
	return &dsp{f, func(time.Duration) {}}, f, m
}

func TestLoad(t *testing.T) {
	d, f, m := fixture()
	path := filepath.Join(t.TempDir(), "boot.bin")
	if err := os.WriteFile(path, m.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(d, []string{"load", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for at, want := range map[int]string{0x11: "\x00\x00\x00\x08", 0x6000: "\x00\x00\x00\x09", 0xf101: "\x00\x41", selfboot.StartPulse: "\x00\x03", hibernate: "\x00\x00", startCore: "\x00\x01"} {
		if string(f.mem[at]) != want {
			t.Errorf("0x%04x holds % x", at, f.mem[at])
		}
	}
	w := m.Blocks[2].Words[2499]
	if got := f.mem[programBase+2499]; !bytes.Equal(got, []byte{byte(w >> 24), byte(w >> 16), byte(w >> 8), byte(w)}) {
		t.Errorf("last program word % x", got)
	}
	if f.largest > 4096 {
		t.Errorf("transfer of %d bytes", f.largest)
	}
	// The core must not start before everything is written.
	for i, at := range f.writes[:len(f.writes)-6] {
		if at == startCore {
			t.Errorf("write %d of %d starts the core", i, len(f.writes))
		}
	}
	if f.writes[0] != hibernate || f.writes[len(f.writes)-1] != hibernate {
		t.Error("the load is not enclosed in hibernation")
	}
}

func TestLoadRefuses(t *testing.T) {
	started := func(f *fakeDSP) bool { return f.mem[startCore] != nil }
	d, f, m := fixture()
	f.corrupt = programBase + 1500
	if err := d.load(m); err == nil || started(f) {
		t.Errorf("bad program memory: %v", err)
	}
	d, f, m = fixture()
	delete(f.mem, pllLock)
	if err := d.load(m); err == nil || len(f.writes) != 0 {
		t.Errorf("no clock: %v, %d writes", err, len(f.writes))
	}
	for name, b := range map[string]selfboot.Block{
		"large data": {Memory: selfboot.DM0, Addr: bankWords, Words: []uint32{1}},
		"reset":      {Addr: softReset, Words: []uint32{0}},
		"program":    {Memory: selfboot.Program, Words: []uint32{1}},
	} {
		d, f, m = fixture()
		m.Blocks = append(m.Blocks, b)
		if err := d.load(m); err == nil || len(f.writes) != 0 {
			t.Errorf("%s: %v, %d writes", name, err, len(f.writes))
		}
	}
}

func TestReadWrite(t *testing.T) {
	d, f, _ := fixture()
	if err := run(d, []string{"write", "0x6001", "0x01000000"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(d, []string{"read", "0x6001", "1"}, &out); err != nil || !strings.Contains(out.String(), "0x01000000 1.0") {
		t.Errorf("%q %v", out.String(), err)
	}
	n := len(f.writes)
	for _, at := range []string{"0xc000", "0xf000", "0x2000", "0x5fff", "0x8000", "0x10000"} {
		if err := run(d, []string{"write", at, "1"}, io.Discard); err == nil {
			t.Errorf("write to %s accepted", at)
		}
	}
	if len(f.writes) != n {
		t.Error("a refused write reached the DSP")
	}
}

// smallDSP repeats its memory after a number of words, as a smaller chip might.
type smallDSP struct {
	*fakeDSP
	words int
}

func (f smallDSP) transfer(tx, rx []byte) error {
	for i := 3; i < len(tx); i += 4 {
		at := int(tx[1])<<8 | int(tx[2]) + (i-3)/4
		if at >= 0xf000 {
			return f.fakeDSP.transfer(tx, rx)
		}
		if at >= dm1Base+f.words {
			at = dm1Base + (at-dm1Base)%f.words
		}
		one, reply := append([]byte{tx[0], byte(at >> 8), byte(at)}, tx[i:i+4]...), make([]byte, 7)
		if err := f.fakeDSP.transfer(one, reply); err != nil {
			return err
		}
		copy(rx[i:i+4], reply[3:])
	}
	return nil
}

func TestProbe(t *testing.T) {
	for words, want := range map[int]string{probeWords: "DM1: 20480 words", 16384: "DM1: 0 words"} {
		d, f, _ := fixture()
		f.corrupt = -1
		d.bus = smallDSP{f, words}
		var out bytes.Buffer
		if err := run(d, []string{"probe"}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "DM0: 20480 words") || !strings.Contains(out.String(), want) {
			t.Errorf("%d words: %s", words, out.String())
		}
		if string(f.mem[hibernate]) != "\x00\x01" {
			t.Error("the core was not left stopped")
		}
	}
}
