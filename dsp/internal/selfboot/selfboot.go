// Package selfboot reads and writes ADAU145x self-boot EEPROM images, as
// SigmaStudio lays them out. It works on bytes only.
package selfboot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

const (
	headerSize = 16
	pageSize   = 256
	lastBlock  = 0x80

	DM0       = 0 // also registers, from RegisterBase
	DM1       = 1
	Program   = 2
	MaxBlocks = 1024

	RegisterBase = 0xf000
	StartPulse   = 0xf401
)

type Block struct {
	Memory, Addr int
	Words        []uint32
}

// IsRegisters reports whether the block sets 16-bit control registers.
func (b Block) IsRegisters() bool { return b.Memory == DM0 && b.Addr >= RegisterBase }

type Image struct {
	Header [headerSize]byte // includes PLL and EEPROM settings
	Blocks []Block
}

// Register returns the value the image gives a control register.
func (m *Image) Register(addr int) (uint16, bool) {
	for _, b := range m.Blocks {
		if i := addr - b.Addr; b.IsRegisters() && i >= 0 && i < len(b.Words) {
			return uint16(b.Words[i]), true
		}
	}
	return 0, false
}

// SetRegister changes a control register. One that the image does not set yet is
// added before START_PULSE, when the DSP is powered up but does not run.
func (m *Image) SetRegister(addr int, v uint16) {
	start, found := len(m.Blocks), false
	for n, b := range m.Blocks {
		if !b.IsRegisters() {
			continue
		}
		if i := addr - b.Addr; i >= 0 && i < len(b.Words) {
			m.Blocks[n].Words = slices.Clone(b.Words)
			m.Blocks[n].Words[i], found = uint32(v), true
		}
		if i := StartPulse - b.Addr; i >= 0 && i < len(b.Words) && start == len(m.Blocks) {
			start = n
		}
	}
	if !found {
		m.Blocks = slices.Insert(m.Blocks, start, Block{Addr: addr, Words: []uint32{uint32(v)}})
	}
}

func sum(data []byte) (s uint64) {
	for i := 0; i+4 <= len(data); i += 4 {
		s += uint64(binary.BigEndian.Uint32(data[i:]))
	}
	return s
}

func Parse(data []byte) (*Image, error) {
	if len(data) < headerSize || !bytes.Equal(data[:4], []byte{0xaa, 0, 0, headerSize}) {
		return nil, errors.New("not a self-boot image")
	}
	m := &Image{Header: [headerSize]byte(data)}
	at := headerSize
	for last := false; !last; {
		if at+8 > len(data) || len(m.Blocks) == MaxBlocks {
			return nil, errors.New("self-boot image has no last block")
		}
		h := data[at : at+8]
		last = h[0] == lastBlock
		if h[0]&^lastBlock != 0 || h[1] > Program || h[6] != 0 || h[7] != 0 {
			return nil, fmt.Errorf("unknown block header % x at %d", h, at)
		}
		b := Block{Memory: int(h[1]), Addr: int(binary.BigEndian.Uint16(h[2:]))}
		at += 8
		end := at + 4*int(binary.BigEndian.Uint16(h[4:]))
		if end > len(data) {
			return nil, errors.New("self-boot image ends inside a block")
		}
		for ; at < end; at += 4 {
			b.Words = append(b.Words, binary.BigEndian.Uint32(data[at:]))
		}
		m.Blocks = append(m.Blocks, b)
	}
	if at+8 > len(data) || binary.BigEndian.Uint64(data[at:]) != sum(data[:at]) {
		return nil, errors.New("wrong checksum in self-boot image")
	}
	return m, nil
}

// New returns an image with a standard header.
func New(blocks ...Block) *Image {
	return &Image{Header: [headerSize]byte{0xaa, 0, 0, headerSize}, Blocks: blocks}
}

// Bytes returns the image, padded with zeros to whole 256-byte pages.
func (m *Image) Bytes() []byte {
	out := slices.Clone(m.Header[:])
	for i, b := range m.Blocks {
		flags := byte(0)
		if i == len(m.Blocks)-1 {
			flags = lastBlock
		}
		out = append(out, flags, byte(b.Memory))
		out = binary.BigEndian.AppendUint16(out, uint16(b.Addr))
		out = binary.BigEndian.AppendUint16(out, uint16(len(b.Words)))
		out = append(out, 0, 0)
		for _, w := range b.Words {
			out = binary.BigEndian.AppendUint32(out, w)
		}
	}
	out = binary.BigEndian.AppendUint64(out, sum(out))
	if pad := len(out) % pageSize; pad != 0 {
		out = append(out, make([]byte, pageSize-pad)...)
	}
	return out
}
