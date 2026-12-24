package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

// The mixer scales. Volume is in half dB from -60, with silence at the bottom.
const (
	volumeSteps  = 120
	volumeBottom = -60.0
	volumeStep   = 0.5

	checkEvery   = time.Second
	saveAfter    = 3 * time.Second
	settle       = 300 * time.Millisecond // the volume ramps and the audio delay
	maxFailures  = 3
	controlsSize = 1 << 20
	maxKnobs     = 24

	loudnessSteps = 10 // of the knob, from off to all of the configured boost
	loudnessRange = 20 // dB below the reference where the boost is complete, as in CamillaDSP
)

// The mixer values of the knobs follow the volume and the switch.
const firstKnob = 2

type control struct{ Address, Count int }

// knob is a filter with an adjustable gain in dB, or a delay in 0.1 ms. Each row of
// Table holds what the program needs for one value, from Min in steps of 1. The
// rows of a loudness knob go from no boost to all of it, and also follow the volume.
type knob struct {
	Name    string
	Address int
	Unit    string
	Min     int
	Initial int
	Table   [][]int32

	Reference float64  // loudness: no boost from this volume in dB up
	Choices   []string // choice: names of the rows
	Outputs   []int    // whose level this is, in dB
}

func (k knob) max() int {
	if k.Unit == "loudness" {
		return loudnessSteps
	}
	return k.Min + len(k.Table) - 1
}

// row picks from the table by the position of the knob and the volume in dB.
func (k knob) row(position int, volume float64) []int32 {
	position = min(max(position, 0), k.max()-k.Min)
	if k.Unit == "loudness" {
		share := min(max((k.Reference-volume)/loudnessRange, 0), 1) * float64(position) / loudnessSteps
		position = int(math.Round(share * float64(len(k.Table)-1)))
	}
	return k.Table[position]
}

// controlName follows ALSA's conventions, by which mixers show "Bass" and "Sub".
// Delays keep their name.
func (k knob) controlName() string {
	name := strings.ReplaceAll(k.Name, "_", " ")
	name = strings.ToUpper(name[:1]) + name[1:]
	if k.Unit == "choice" {
		return name
	}
	if k.Unit == "0.1 ms" {
		return strings.Replace(name, " delay", " Delay", 1)
	}
	if k.Name == "bass" || k.Name == "treble" {
		return "Tone Control - " + name
	}
	return name + " Playback Volume"
}

type program struct {
	image    *selfboot.Image
	controls map[string]control
	knobs    []knob
}

// readProgram reads a boot image and the list of controls beside it.
func readProgram(path string) (*program, error) {
	data, err := readLimited(path, 1<<18)
	if err != nil {
		return nil, err
	}
	listPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".controls.json"
	text, err := readLimited(listPath, controlsSize)
	if err != nil {
		return nil, err
	}
	var list struct {
		Sum      string `json:"image_sha256"`
		Controls map[string]control
		Knobs    []knob
	}
	if err := json.Unmarshal(text, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", listPath, err)
	}
	if list.Sum != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return nil, fmt.Errorf("%s belongs to another image", listPath)
	}
	for _, name := range []string{"volume", "mute", "position", "outputs"} {
		if c, ok := list.Controls[name]; !ok || !inData(c.Address, max(c.Count, 1)) {
			return nil, fmt.Errorf("%s has no usable %q control", listPath, name)
		}
	}
	if len(list.Knobs) > maxKnobs {
		return nil, fmt.Errorf("%s has more than %d knobs", listPath, maxKnobs)
	}
	for i, k := range list.Knobs {
		if k.Unit == "loudness" { // the program starts at a row, the knob with the configured boost
			k.Min, k.Initial = 0, loudnessSteps
			list.Knobs[i] = k
		}
		ok := knobName.MatchString(k.Name) && (k.Unit == "dB" || k.Unit == "0.1 ms" || k.Unit == "loudness" || k.Unit == "choice") && len(k.Table) > 1 && k.Initial >= k.Min && k.Initial <= k.max()
		if k.Unit == "choice" {
			ok = ok && k.Min == 0 && len(k.Choices) == len(k.Table) && !slices.ContainsFunc(k.Choices, func(c string) bool { return c == "" || len(c) > 60 })
		}
		for _, row := range k.Table {
			ok = ok && len(row) > 0 && len(row) == len(k.Table[0]) && inData(k.Address, len(row))
		}
		if !ok {
			return nil, fmt.Errorf("%s: knob %q is not usable; names are up to 24 letters, digits and _", listPath, k.Name)
		}
	}
	m, err := selfboot.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &program{m, list.Controls, list.Knobs}, nil
}

var knobName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,23}$`)

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s is too large", path)
	}
	return data, err
}

// knobs are the mixer controls: volume, playback switch and the program's own.
type knobs interface {
	Values() ([]int, error)
	Set(i, value int) error
	Wait(time.Duration) error
	Close() error
}

type muter interface{ Mute(bool) error }

// server keeps a program running in the DSP and copies the mixer to it.
type server struct {
	dsp       *dsp
	program   *program
	mute      muter
	statePath string // remembers the knobs
	log       func(format string, args ...any)
	now       func() time.Time

	written  map[int][]uint32 // by address
	failures int
	saved    []int // knobs
	seen     []int // knobs at the last look
	changed  time.Time
}

func fixed(v float64) uint32 { return uint32(int32(math.Round(v * (1 << 24)))) }

// measureChoices are the positions of the "Measure" control: off, or one pair of
// outputs at a time without adjustments, for slopify-room.
func (p *program) measureChoices() []string {
	list := []string{"Off"}
	for _, k := range p.knobs {
		if k.Outputs != nil {
			list = append(list, strings.TrimSuffix(k.controlName(), " Playback Volume"))
		}
	}
	return list
}

// measured gives the row of a knob while the pair is measured, or nil for silence.
func (s *server) measured(k knob, pair int) []int32 {
	switch {
	case k.Outputs != nil:
		for _, o := range s.program.knobs {
			if o.Outputs != nil {
				if pair--; pair == 0 && o.Name == k.Name {
					return k.Table[-k.Min]
				}
			}
		}
		return nil
	case k.Unit == "dB" && k.Min <= 0 && k.max() >= 0:
		return k.Table[-k.Min]
	}
	return k.Table[0] // no delay, no crossover, no loudness boost
}

// words converts mixer values to what the program expects at each address.
func (s *server) words(v []int) map[int][]uint32 {
	pair := 0
	if at := firstKnob + len(s.program.knobs); at < len(v) {
		pair = v[at]
	}
	volume, mute := 0.0, 1.0
	db := volumeBottom + volumeStep*float64(v[0])
	if v[0] > 0 {
		volume = math.Pow(10, db/20)
	}
	if v[1] != 0 {
		mute = 0
	}
	w := map[int][]uint32{
		s.program.controls["volume"].Address: {fixed(volume)},
		s.program.controls["mute"].Address:   {fixed(mute)},
	}
	for i, k := range s.program.knobs {
		row := k.row(v[firstKnob+i], db)
		if pair > 0 {
			if row = s.measured(k, pair); row == nil {
				row = []int32{0}
			}
		}
		for _, c := range row {
			w[k.Address] = append(w[k.Address], uint32(c))
		}
	}
	return w
}

// apply writes what changed and reads it back.
func (s *server) apply(v []int) error {
	for at, w := range s.words(v) {
		if slices.Equal(s.written[at], w) {
			continue
		}
		if err := s.dsp.writeWords(at, w); err != nil {
			return err
		}
		s.written[at] = w
	}
	return s.check()
}

// check notices a DSP that was reset, stopped or given another program, or whose
// program does not process samples.
func (s *server) check() error {
	for _, r := range []struct {
		addr int
		want uint16
		what string
	}{{pllLock, 1, "clock is not running"}, {hibernate, 0, "is hibernating"}, {panicFlag, 0, "reported an error"}} {
		if got, err := s.dsp.register(r.addr); err != nil {
			return err
		} else if got != r.want {
			return fmt.Errorf("the DSP %s (register 0x%04x reads 0x%04x)", r.what, r.addr, got)
		}
	}
	first, moved := uint32(0), false
	for i := 0; i < 4 && !moved; i++ {
		got, err := s.dsp.readWords(s.program.controls["position"].Address, 1)
		if err != nil {
			return err
		}
		moved = i > 0 && got[0] != first
		first = got[0]
		if !moved {
			s.dsp.sleep(time.Millisecond)
		}
	}
	if !moved {
		return errors.New("the DSP's program does not process samples")
	}
	for at, w := range s.written {
		got, err := s.dsp.readWords(at, len(w))
		if err != nil {
			return err
		}
		if !slices.Equal(got, w) {
			return fmt.Errorf("the DSP's memory at 0x%04x reads %08x, not %08x", at, got, w)
		}
	}
	return nil
}

// start loads the program with the amplifiers muted, and unmutes them once it
// runs with the mixer's settings.
func (s *server) start(v []int) error {
	if err := s.mute.Mute(true); err != nil {
		return err
	}
	s.written = map[int][]uint32{}
	if err := s.dsp.load(s.program.image); err != nil {
		return err
	}
	if err := s.apply(v); err != nil {
		return err
	}
	s.dsp.sleep(settle)
	if err := s.check(); err != nil {
		return err
	}
	if err := s.checkOutputs(); err != nil {
		return err
	}
	return s.mute.Mute(false)
}

// checkOutputs looks at what would be heard. The program limits it to 12 dB over
// the volume and the output's own level, so more means that those do not work.
func (s *server) checkOutputs() error {
	out := s.program.controls["outputs"]
	volume := float64(int32(s.written[s.program.controls["volume"].Address][0])) / (1 << 24)
	limit := func(ch int) float64 {
		most := 4 * volume
		for _, k := range s.program.knobs {
			if slices.Contains(k.Outputs, ch) {
				most *= float64(int32(s.written[k.Address][0])) / (1 << 24)
			}
		}
		return most + 0.001 // -60 dB for the end of the ramp
	}
	for range 50 {
		got, err := s.dsp.readWords(out.Address, max(out.Count, 1))
		if err != nil {
			return err
		}
		for ch, w := range got {
			if v := math.Abs(float64(int32(w)) / (1 << 24)); v > limit(ch) {
				return fmt.Errorf("output %d plays at %.4f, which is too loud for a volume of %.4f; staying muted", ch, v, volume)
			}
		}
	}
	return nil
}

// savedKnobs reads lines of a name and a value. Other knobs start as configured.
func (s *server) savedKnobs() []int {
	saved := map[string]int{}
	if s.statePath != "" {
		if data, err := readLimited(s.statePath, 1024); err == nil {
			for line := range strings.Lines(string(data)) {
				name, db, _ := strings.Cut(strings.TrimSpace(line), " ")
				if n, err := strconv.Atoi(db); err == nil {
					saved[name] = n
				}
			}
		}
	}
	v := make([]int, len(s.program.knobs))
	for i, k := range s.program.knobs {
		db, ok := saved[k.Name]
		if !ok || db < k.Min || db > k.max() {
			db = k.Initial
		}
		v[i] = db - k.Min
	}
	return v
}

// save writes the knobs once they have been left alone, to spare the flash.
func (s *server) save(v []int) error {
	if !slices.Equal(v, s.seen) {
		s.seen, s.changed = v, s.now()
	}
	if s.statePath == "" || slices.Equal(v, s.saved) || s.now().Sub(s.changed) < saveAfter {
		return nil
	}
	s.saved = v
	var text []byte
	for i, k := range s.program.knobs {
		text = fmt.Appendf(text, "%s %d\n", k.Name, v[i]+k.Min)
	}
	if err := os.WriteFile(s.statePath+".tmp", text, 0o644); err != nil {
		return err
	}
	return os.Rename(s.statePath+".tmp", s.statePath)
}

// run follows the mixer until the context ends. The amplifiers are muted on
// every way out of it, except if the program is killed.
func (s *server) run(ctx context.Context, k knobs) (err error) {
	defer func() { err = errors.Join(err, s.mute.Mute(true)) }()
	values, err := k.Values()
	if err != nil {
		return err
	}
	last := firstKnob + len(s.program.knobs)
	s.saved = values[firstKnob:last]
	s.seen = s.saved
	if err := s.start(values); err != nil {
		return err
	}
	s.log("DSP program running")
	for ctx.Err() == nil {
		if err := k.Wait(checkEvery); err != nil {
			return err
		}
		if ctx.Err() != nil {
			break
		}
		if values, err = k.Values(); err != nil {
			return err
		}
		if fault := s.apply(values); fault != nil {
			if s.failures++; s.failures >= maxFailures {
				return fault
			}
			s.log("%v; loading the program again", fault)
			if err := s.start(values); err != nil {
				s.log("%v", err)
			}
			continue
		}
		s.failures = 0
		if err := s.save(values[firstKnob:last]); err != nil {
			s.log("saving the knobs: %v", err)
		}
	}
	return nil
}
