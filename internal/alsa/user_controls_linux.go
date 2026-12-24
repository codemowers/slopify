package alsa

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	accessTLVWrite = 1 << 5
	accessUserElem = 1 << 29
	elemEnumerated = 3
)

// UserControl describes a mixer control that a program provides on an existing
// card. A Switch is 0 or 1; other controls are linear in dB if StepDB is set.
type UserControl struct {
	Name          string
	Switch        bool
	Min, Max      int
	MinDB, StepDB int // hundredths of a dB, at Min and per step
	MuteAtMin     bool
	Choices       []string // a list instead of a number, which then counts from 0
	Initial       int
}

// UserControls are the controls of one program, removed again by Close.
type UserControls struct {
	fd  int
	ids []elemID
}

// AddUserControls adds controls to a card. Controls that a killed program left
// behind are replaced. No other client can change one before it has its first value.
func AddUserControls(card string, controls []UserControl) (*UserControls, error) {
	m, err := OpenMixer(card)
	if err != nil {
		return nil, err
	}
	fd, err := m.open()
	if err != nil {
		return nil, err
	}
	u := &UserControls{fd: fd}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("another program provides controls on this card: %w", err)
	}
	for _, c := range controls {
		if err := u.add(m, c); err != nil {
			u.Close()
			return nil, fmt.Errorf("adding ALSA control %q: %w", c.Name, err)
		}
	}
	subscribe := int32(1)
	if err := ioctl(fd, iocControl(3, 0x16, 4), unsafe.Pointer(&subscribe)); err != nil {
		u.Close()
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		u.Close()
		return nil, err
	}
	return u, nil
}

func (u *UserControls) add(m *Mixer, c UserControl) error {
	id, err := namedElem(c.Name)
	if err != nil {
		return err
	}
	if old, err := m.info(u.fd, c.Name); err == nil {
		if old.access&accessUserElem == 0 {
			return fmt.Errorf("the card already has it")
		}
		if err := u.remove(&old.id); err != nil {
			return err
		}
	}
	info := elemInfo{id: id, kind: elemBoolean, access: accessRead | accessWrite, count: 1}
	switch {
	case c.Choices != nil:
		info.kind = elemEnumerated
	case c.Switch:
		c.Min, c.Max = 0, 1
	default:
		info.kind = elemInteger
		if c.StepDB != 0 {
			info.access |= accessTLVRead | accessTLVWrite
		}
	}
	putWord(info.value[0:], c.Min)
	putWord(info.value[wordSize:], c.Max)
	putWord(info.value[2*wordSize:], 1)
	if c.Choices != nil {
		names := []byte(strings.Join(c.Choices, "\x00") + "\x00")
		var pin runtime.Pinner
		pin.Pin(&names[0])
		defer pin.Unpin()
		// The union's enumerated member: items, item, name[64], names_ptr, names_length.
		clear(info.value[:])
		binary.NativeEndian.PutUint32(info.value[0:], uint32(len(c.Choices)))
		binary.NativeEndian.PutUint64(info.value[72:], uint64(uintptr(unsafe.Pointer(&names[0]))))
		binary.NativeEndian.PutUint32(info.value[80:], uint32(len(names)))
	}
	if err := ioctl(u.fd, iocControl(3, 0x17, unsafe.Sizeof(info)), unsafe.Pointer(&info)); err != nil {
		return err
	}
	// Adding locks the control to this descriptor until it is ready.
	added, err := m.info(u.fd, c.Name)
	if err != nil {
		return err
	}
	u.ids = append(u.ids, added.id)
	if c.StepDB != 0 {
		step := uint32(c.StepDB)
		if c.MuteAtMin {
			step |= tlvDBMute
		}
		tlv := [6]uint32{added.id.numid, 16, tlvDBScale, 8, uint32(int32(c.MinDB)), step}
		if err := ioctl(u.fd, iocControl(3, 0x1b, 8), unsafe.Pointer(&tlv)); err != nil {
			return fmt.Errorf("dB scale: %w", err)
		}
	}
	if err := u.Set(len(u.ids)-1, c.Initial); err != nil {
		return err
	}
	return ioctl(u.fd, iocControl(1, 0x15, unsafe.Sizeof(added.id)), unsafe.Pointer(&added.id))
}

func (u *UserControls) remove(id *elemID) error {
	return ioctl(u.fd, iocControl(3, 0x19, unsafe.Sizeof(*id)), unsafe.Pointer(id))
}

// Values returns the current value of every control, in the order added.
func (u *UserControls) Values() ([]int, error) {
	values := make([]int, len(u.ids))
	for i, id := range u.ids {
		v := elemValue{id: id}
		if err := ioctl(u.fd, iocElemRead, unsafe.Pointer(&v)); err != nil {
			return nil, err
		}
		values[i] = word(v.value[:])
	}
	return values, nil
}

func (u *UserControls) Set(i, value int) error {
	v := elemValue{id: u.ids[i]}
	putWord(v.value[:], value)
	return ioctl(u.fd, iocElemWrite, unsafe.Pointer(&v))
}

// Wait returns after a mixer event, or when the time is up. Events only wake
// the caller, which then reads the latest values.
func (u *UserControls) Wait(limit time.Duration) error {
	poll := []unix.PollFd{{Fd: int32(u.fd), Events: unix.POLLIN}}
	if n, err := unix.Poll(poll, int(limit.Milliseconds())); err == unix.EINTR || n == 0 && err == nil {
		return nil
	} else if err != nil {
		return err
	}
	if poll[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
		return fmt.Errorf("the sound card is gone")
	}
	buf := make([]byte, 4096)
	for range 64 {
		if _, err := unix.Read(u.fd, buf); err == unix.EAGAIN {
			return nil
		} else if err != nil && err != unix.EINTR {
			return err
		}
	}
	return nil
}

func (u *UserControls) Close() error {
	var failed error
	for _, id := range slices.Backward(u.ids) {
		if err := u.remove(&id); err != nil && failed == nil {
			failed = err
		}
	}
	if err := unix.Close(u.fd); err != nil && failed == nil {
		failed = err
	}
	return failed
}
