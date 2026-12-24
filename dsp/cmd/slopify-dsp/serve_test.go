package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeKnobs runs one step of a script at every Wait.
type fakeKnobs struct {
	values []int
	steps  []func()
	done   func()
}

func (k *fakeKnobs) Values() ([]int, error) { return slices.Clone(k.values), nil }
func (k *fakeKnobs) Set(i, v int) error     { k.values[i] = v; return nil }
func (k *fakeKnobs) Close() error           { return nil }
func (k *fakeKnobs) Wait(time.Duration) error {
	if len(k.steps) == 0 {
		k.done()
		return nil
	}
	step := k.steps[0]
	k.steps = k.steps[1:]
	step()
	return nil
}

type fakeMute struct {
	history []bool
	on      func(bool)
}

func (m *fakeMute) Mute(on bool) error {
	m.history = append(m.history, on)
	if m.on != nil {
		m.on(on)
	}
	return nil
}

func serverFixture(t *testing.T) (*server, *fakeDSP, *fakeMute) {
	t.Helper()
	d, f, m := fixture()
	f.mem[panicFlag] = []byte{0, 0}
	f.position = 24
	path := filepath.Join(t.TempDir(), "boot.bin")
	list := fmt.Sprintf(`{"image_sha256": "%x", "controls": {"volume": {"address": 16}, "mute": {"address": 17}, "position": {"address": 24}, "outputs": {"address": 30, "count": 2}}, "knobs": [
		{"name": "bass", "address": 18, "unit": "dB", "min": -1, "initial": 0, "table": [[1, 2], [3, 4], [5, -6]]},
		{"name": "sub_level", "address": 20, "unit": "dB", "min": -2, "initial": -1, "table": [[16777216], [33554432]]}]}`, sha256.Sum256(m.Bytes()))
	if err := errors.Join(os.WriteFile(path, m.Bytes(), 0o600), os.WriteFile(strings.TrimSuffix(path, ".bin")+".controls.json", []byte(list), 0o600)); err != nil {
		t.Fatal(err)
	}
	p, err := readProgram(path)
	if err != nil {
		t.Fatal(err)
	}
	mute := &fakeMute{}
	return &server{dsp: d, program: p, mute: mute, log: t.Logf, now: time.Now}, f, mute
}

func (f *fakeDSP) value(at int) float64 {
	return float64(int32(binary.BigEndian.Uint32(f.mem[at]))) / (1 << 24)
}

func TestServe(t *testing.T) {
	s, f, mute := serverFixture(t)
	s.statePath = filepath.Join(t.TempDir(), "bass")
	clock := time.Unix(0, 0)
	s.now = func() time.Time { return clock }
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("%s is %g, want %g", what, got, want)
		}
	}
	mute.on = func(on bool) {
		if !on && len(mute.history) == 2 {
			near("volume before unmuting", f.value(16), 0.01)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	k := &fakeKnobs{values: []int{40, 1, 1, 1}, done: cancel}
	k.steps = []func(){
		func() { near("bass", f.value(18), 3.0/(1<<24)); k.values = []int{80, 0, 2, 0} },
		func() {
			near("volume", f.value(16), 0.1)
			near("mute", f.value(17), 1)
			near("bass, second word", f.value(19), -6.0/(1<<24))
			near("sub", f.value(20), 1)
			if !slices.Equal(s.savedKnobs(), []int{1, 1}) {
				t.Error("the knobs were saved at once")
			}
			clock = clock.Add(saveAfter)
			k.values = []int{0, 1, 2, 0}
		},
		func() {
			near("volume at the bottom", f.value(16), 0)
			if !slices.Equal(s.savedKnobs(), []int{2, 0}) {
				t.Error("the knobs were not saved")
			}
			k.values = []int{120, 1, 2, 0}
		},
		func() { near("full volume", f.value(16), 1) },
	}
	if err := s.run(ctx, k); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mute.history, []bool{true, false, true}) {
		t.Errorf("mute pin: %v", mute.history)
	}
}

func TestServeReloads(t *testing.T) {
	s, f, mute := serverFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	k := &fakeKnobs{values: []int{40, 1, 1, 1}, done: cancel}
	k.steps = []func(){
		func() { f.mem[16] = []byte{1, 2, 3, 4} }, // another program
		func() {
			if f.value(16) > 0.011 {
				t.Errorf("the volume is %g after a reload", f.value(16))
			}
		},
	}
	if err := s.run(ctx, k); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mute.history, []bool{true, false, true, false, true}) {
		t.Errorf("mute pin: %v", mute.history)
	}
}

func TestServeGivesUpMuted(t *testing.T) {
	s, f, mute := serverFixture(t)
	k := &fakeKnobs{values: []int{40, 1, 1, 1}, done: func() { t.Fatal("kept running") }}
	for range 10 {
		k.steps = append(k.steps, func() { f.mem[pllLock] = []byte{0, 0} })
	}
	if err := s.run(context.Background(), k); err == nil || !strings.Contains(err.Error(), "clock") {
		t.Errorf("got %v", err)
	}
	if !mute.history[len(mute.history)-1] {
		t.Error("left unmuted")
	}
	f.mem[pllLock], mute.history = []byte{0, 1}, nil
	f.corrupt = 0x11
	if err := s.run(context.Background(), k); err == nil || slices.Contains(mute.history, false) {
		t.Errorf("a failed load unmuted the amplifiers: %v %v", err, mute.history)
	}
}

func TestKnobNames(t *testing.T) {
	for k, want := range map[[2]string]string{{"bass", "dB"}: "Tone Control - Bass", {"sub_level", "dB"}: "Sub level Playback Volume",
		{"speaker_AB_delay", "0.1 ms"}: "Speaker AB Delay", {"SPDIF_delay", "0.1 ms"}: "SPDIF Delay", {"crossover", "choice"}: "Crossover"} {
		if got := (knob{Name: k[0], Unit: k[1]}).controlName(); got != want {
			t.Errorf("%q is called %q", k[0], got)
		}
	}
}

// The boost must follow the volume by itself, and the knob scales it.
func TestLoudnessFollowsVolume(t *testing.T) {
	s, _, _ := serverFixture(t)
	k := knob{Name: "loudness", Address: 40, Unit: "loudness", Reference: -20, Initial: loudnessSteps}
	for i := range 41 {
		k.Table = append(k.Table, []int32{int32(i)})
	}
	s.program.knobs = []knob{k}
	if got := s.savedKnobs(); got[0] != loudnessSteps {
		t.Errorf("starts at %d", got[0])
	}
	for _, c := range []struct{ volume, knob, row int }{ // the volume in half dB from -60
		{120, 10, 0}, {80, 10, 0}, {79, 10, 1}, {60, 10, 20}, {40, 10, 40}, {0, 10, 40},
		{60, 5, 10}, {40, 5, 20}, {40, 0, 0}, {40, 99, 40},
	} {
		if got := s.words([]int{c.volume, 1, c.knob})[40]; len(got) != 1 || int(got[0]) != c.row {
			t.Errorf("volume %d, knob %d: row %v, want %d", c.volume, c.knob, got, c.row)
		}
	}
}

// An output's own level moves the limit of that output only.
func TestServeChecksOutputLevels(t *testing.T) {
	for ch, silent := range map[int]bool{30: false, 31: true} {
		s, f, mute := serverFixture(t)
		s.program.knobs[1].Outputs = []int{0} // at address 30, with a gain of 2
		f.mem[ch] = []byte{0, 0x0f, 0, 0}     // 0.059, over 4 times -40 dB but not 8 times
		ctx, cancel := context.WithCancel(context.Background())
		s.run(ctx, &fakeKnobs{values: []int{40, 1, 1, 1}, done: cancel})
		if got := !slices.Contains(mute.history, false); got != silent {
			t.Errorf("output at %d: mute pin %v", ch, mute.history)
		}
	}
}

func TestMeasureChoosesOnePair(t *testing.T) {
	s, _, _ := serverFixture(t)
	level := func(name string, at int) knob {
		return knob{Name: name, Address: at, Unit: "dB", Min: -1, Table: [][]int32{{1}, {2}, {3}}, Outputs: []int{0, 1}}
	}
	s.program.knobs = []knob{
		{Name: "bass", Address: 40, Unit: "dB", Min: -1, Table: [][]int32{{1}, {2}, {3}}},
		{Name: "crossover", Address: 41, Unit: "choice", Table: [][]int32{{0}, {9}}},
		level("speaker_AB", 42), level("speaker_CD", 43),
		{Name: "speaker_AB_delay", Address: 44, Unit: "0.1 ms", Table: [][]int32{{0}, {9}}},
	}
	if got := s.program.measureChoices(); !slices.Equal(got, []string{"Off", "Speaker AB", "Speaker CD"}) {
		t.Errorf("%q", got)
	}
	for pair, want := range [][5]uint32{{3, 9, 1, 3, 9}, {2, 0, 2, 0, 0}, {2, 0, 0, 2, 0}} {
		w := s.words([]int{40, 1, 2, 1, 0, 2, 1, pair})
		for i, v := range want {
			if got := w[40+i]; len(got) != 1 || got[0] != v {
				t.Errorf("measuring %d: address %d gets %v, want %d", pair, 40+i, got, v)
			}
		}
	}
}

func TestServeNeedsRunningProgram(t *testing.T) {
	s, f, mute := serverFixture(t)
	f.stuck, f.mem[24] = true, []byte{0, 0, 0, 5}
	k := &fakeKnobs{values: []int{40, 1, 1, 1}}
	if err := s.run(context.Background(), k); err == nil || !strings.Contains(err.Error(), "samples") || slices.Contains(mute.history, false) {
		t.Errorf("a program that hangs was unmuted: %v %v", err, mute.history)
	}
}

func TestServeStaysMutedWhenTooLoud(t *testing.T) {
	for level, silent := range map[byte]bool{0x02: true, 0x00: false} { // 2/256 and nothing over 4 times -60 dB
		s, f, mute := serverFixture(t)
		f.mem[31] = []byte{0, level, 0, 0}
		ctx, cancel := context.WithCancel(context.Background())
		k := &fakeKnobs{values: []int{1, 1, 1, 1}, done: cancel}
		err := s.run(ctx, k)
		if got := !slices.Contains(mute.history, false); got != silent || silent && !strings.Contains(err.Error(), "too loud") {
			t.Errorf("level %d: %v, mute pin %v", level, err, mute.history)
		}
	}
}
