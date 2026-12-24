package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/codemowers/slopify/internal/linuxioctl"
)

const spiHz = 1_000_000 // as HiFiBerry's own software uses

// spiTransfer is the kernel's struct spi_ioc_transfer.
type spiTransfer struct {
	tx, rx         uint64
	length, speed  uint32
	delay          uint16
	bits, csChange uint8
	txBits, rxBits uint8
	wordDelay, pad uint8
}

type spiDevice struct{ file *os.File }

func openSPI(path string) (bus, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("%w (is SPI enabled in config.txt?)", err)
	}
	mode := uint8(0)
	if err := ioctl(f, linuxioctl.Request(1, 'k', 1, 1), unsafe.Pointer(&mode)); err != nil {
		f.Close()
		return nil, fmt.Errorf("set SPI mode: %w", err)
	}
	return &spiDevice{f}, nil
}

func (d *spiDevice) transfer(tx, rx []byte) error {
	t := spiTransfer{
		tx: uint64(uintptr(unsafe.Pointer(&tx[0]))), rx: uint64(uintptr(unsafe.Pointer(&rx[0]))),
		length: uint32(len(tx)), speed: spiHz, bits: 8,
	}
	// The kernel sees the buffers only as integers, so keep them in place.
	var pin runtime.Pinner
	pin.Pin(&tx[0])
	pin.Pin(&rx[0])
	defer pin.Unpin()
	if err := ioctl(d.file, linuxioctl.Request(1, 'k', 0, unsafe.Sizeof(t)), unsafe.Pointer(&t)); err != nil {
		return fmt.Errorf("SPI transfer: %w", err)
	}
	return nil
}

func ioctl(f *os.File, request uintptr, arg unsafe.Pointer) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}
