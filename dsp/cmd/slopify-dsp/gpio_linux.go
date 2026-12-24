package main

import (
	"fmt"
	"os"
	"unsafe"

	"github.com/codemowers/slopify/internal/linuxioctl"
)

// lineRequest and lineValues are the kernel's struct gpio_v2_line_request and
// gpio_v2_line_values.
type lineRequest struct {
	offsets  [64]uint32
	consumer [32]byte
	flags    uint64
	attrs    uint32
	_        [5]uint32
	attr     [10]struct {
		id, _  uint32
		values uint64
		mask   uint64
	}
	lines, buffer uint32
	_             [5]uint32
	fd            int32
}

type lineValues struct{ bits, mask uint64 }

const (
	lineOutput   = 1 << 3
	attrOutValue = 2
)

// mutePin mutes the amplifiers while high. The pin keeps its last level when the
// program ends, however it ends.
type mutePin struct{ line *os.File }

func openMute(chip string, offset int) (*mutePin, error) {
	f, err := os.OpenFile(chip, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := lineRequest{flags: lineOutput, attrs: 1, lines: 1}
	r.offsets[0] = uint32(offset)
	copy(r.consumer[:], "slopify-dsp mute")
	r.attr[0].id, r.attr[0].values, r.attr[0].mask = attrOutValue, 1, 1 // starts muted
	if err := ioctl(f, linuxioctl.Request(3, 0xb4, 0x07, unsafe.Sizeof(r)), unsafe.Pointer(&r)); err != nil {
		return nil, fmt.Errorf("GPIO %d on %s: %w", offset, chip, err)
	}
	return &mutePin{os.NewFile(uintptr(r.fd), "mute pin")}, nil
}

func (p *mutePin) Mute(on bool) error {
	v := lineValues{mask: 1}
	if on {
		v.bits = 1
	}
	if err := ioctl(p.line, linuxioctl.Request(3, 0xb4, 0x0f, unsafe.Sizeof(v)), unsafe.Pointer(&v)); err != nil {
		return fmt.Errorf("mute pin: %w", err)
	}
	return nil
}
