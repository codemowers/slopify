package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/codemowers/slopify/internal/alsa"
	"golang.org/x/sys/unix"
)

// Controls of slopify-dsp. The positions of measureControl are off, then the pairs.
const (
	volumeControl  = "DSP Playback Volume"
	switchControl  = "DSP Playback Switch"
	measureControl = "Measure"

	startVolume = -45.0 // dB; the sweeps are another 6 dB lower
	mostVolume  = -20.0
	wantedPeak  = -12.0 // dB of the microphone's full scale
)

var speakerPairs = []string{"Speaker AB", "Speaker CD"}

type microphone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type description struct {
	Ready       bool         `json:"ready"`
	Reason      string       `json:"reason,omitempty"`
	Microphones []microphone `json:"microphones"`
	Status      status       `json:"status"`
}

func describe(card string, st status) description {
	d := description{Microphones: microphones(), Status: st}
	m, err := alsa.OpenMixer(card)
	if err == nil {
		_, err = m.Choice(measureControl)
	}
	if d.Ready = err == nil; !d.Ready {
		d.Reason = "The DSP service is not running, or its speaker file uses one pair of outputs only."
	}
	if st.State == "running" && !busy() {
		d.Status = status{State: "failed", Error: "The measurement was interrupted."}
	}
	return d
}

// microphones are the cards that can record.
func microphones() []microphone {
	list := []microphone{}
	devices, _ := filepath.Glob("/proc/asound/card[0-9]*/pcm0c/info")
	for _, path := range devices {
		dir := filepath.Dir(filepath.Dir(path))
		id, err := os.ReadFile(filepath.Join(dir, "id"))
		if err != nil {
			continue
		}
		m := microphone{ID: strings.TrimSpace(string(id))}
		m.Name = m.ID
		info, _ := os.ReadFile(path)
		for line := range strings.Lines(string(info)) {
			if name, ok := strings.CutPrefix(line, "id: "); ok && strings.TrimSpace(name) != "" {
				m.Name = strings.TrimSpace(name)
			}
		}
		if data, err := os.ReadFile(filepath.Join("/sys/class/sound", filepath.Base(dir), "device/../product")); err == nil {
			m.Name = strings.TrimSpace(string(data))
		}
		list = append(list, m)
	}
	return list
}

const lockPath = "/var/run/slopify-room.lock"

func lock() (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("a measurement is already running")
	}
	return f, nil
}

func busy() bool {
	f, err := lock()
	if err == nil {
		f.Close()
	}
	return err != nil
}

func measure(ctx context.Context, card, mic, player string, file store) (err error) {
	held, err := lock()
	if err != nil {
		return err
	}
	defer held.Close()
	report := func(step string, percent int) { file.write(status{State: "running", Step: step, Percent: percent}) }
	report("Preparing", 0)
	var found *result
	defer func() {
		st := status{State: "done", Percent: 100, Result: found}
		if ctx.Err() != nil {
			err = errors.New("stopped")
		}
		if err != nil {
			st.State, st.Error = "failed", err.Error()
		}
		err = errors.Join(err, file.write(st))
	}()

	m, err := alsa.OpenMixer(card)
	if err != nil {
		return err
	}
	if _, err := m.Choice(measureControl); err != nil {
		return errors.New("the DSP service is not running")
	}
	var pairs []string
	for _, name := range speakerPairs {
		if _, err := m.Integer(name + " Playback Volume"); err == nil {
			pairs = append(pairs, name)
		}
	}
	if len(pairs) < 2 {
		return errors.New("the speaker file has to use both pairs of speaker outputs")
	}
	scale, err := m.Integer(volumeControl)
	if err != nil || scale.Scale == nil || scale.Scale.Step <= 0 {
		return errors.New("the DSP's volume control is not usable")
	}
	setVolume := func(db float64) error {
		v := int(math.Round((db*100 - float64(scale.Scale.Min)) / float64(scale.Scale.Step)))
		return m.SetValue(volumeControl, min(max(v, scale.Min), scale.Max))
	}
	volume, err := m.Values(volumeControl)
	if err != nil {
		return err
	}
	unmuted, err := m.Switches(switchControl)
	if err != nil {
		return err
	}

	// Whatever happens, leave the knobs and the player as they were.
	restart := player != "" && exec.Command(player, "running").Run() == nil
	defer func() {
		failed := errors.Join(m.SetValue(volumeControl, 0), m.SetChoice(measureControl, 0), m.SetSwitch(switchControl, unmuted[0] != 0))
		if restart {
			failed = errors.Join(failed, exec.Command(player, "start").Run())
			time.Sleep(4 * time.Second) // it sets its own volume when it starts
		}
		err = errors.Join(err, failed, m.SetValue(volumeControl, volume[0]))
	}()
	if restart {
		if err := exec.Command(player, "stop").Run(); err != nil {
			return fmt.Errorf("stopping the player: %w", err)
		}
		time.Sleep(time.Second)
	}
	if err := errors.Join(setVolume(startVolume), m.SetChoice(measureControl, 1), m.SetSwitch(switchControl, true)); err != nil {
		return err
	}
	t := take{card: "hw:" + card + ",0", mic: "hw:" + mic + ",0", mixer: m}

	// One short sweep from each pair shows how loud to play.
	db := startVolume
	for round := 0; ; round++ {
		report("Checking the level", 5+5*round)
		noise, peak, err := t.level(ctx, len(pairs))
		if err != nil {
			return err
		}
		if peak >= 0.98 && db <= startVolume {
			return errors.New("the microphone is overloaded at the lowest volume; lower its gain or move it away")
		}
		if peak > 10*noise {
			db = min(db+min(wantedPeak-20*math.Log10(peak), 25), mostVolume)
			break
		}
		if db >= mostVolume || round == 3 {
			return errors.New("the microphone does not hear the speakers; check its connection, gain and mute switch")
		}
		db = min(db+10, mostVolume)
		if err := setVolume(db); err != nil {
			return err
		}
	}
	if err := setVolume(db); err != nil {
		return err
	}
	report("Playing sweeps", 25)
	recording, err := t.sweeps(ctx, len(pairs), func(part float64) { report("Playing sweeps", 25+int(55*part)) })
	if err != nil {
		return err
	}
	for _, v := range recording {
		if math.Abs(v) >= 0.999 {
			return errors.New("the microphone was overloaded; lower its gain or move it away")
		}
	}
	m.SetValue(volumeControl, 0)
	found, err = analyse(recording, pairs, func(done, of int) { report("Calculating", 80+15*done/of) })
	return err
}

// take plays to the DSP while it records.
type take struct {
	card, mic string
	mixer     *alsa.Mixer
}

// event selects a pair of outputs once this frame is heard.
type event struct{ frame, choice int }

// level plays a one-second sweep from both sides of each pair and gives the
// microphone's noise and peak.
func (t take) level(ctx context.Context, pairs int) (noise, peak float64, err error) {
	s := sweep(1)
	step := len(s) + rate/2
	out := make([][2]float64, leadIn+pairs*step)
	events := []event{{0, 1}}
	for p := range pairs {
		for i, v := range s {
			out[leadIn+p*step+i] = [2]float64{v, v}
		}
		if p > 0 {
			events = append(events, event{leadIn + p*step - rate/4, p + 1})
		}
	}
	in, err := t.play(ctx, out, events, nil)
	if err != nil {
		return 0, 0, err
	}
	const quiet = rate / 2
	mean := 0.0
	for _, v := range in[quiet/2 : quiet] {
		mean += v / (quiet / 2)
	}
	for _, v := range in[quiet/2 : quiet] {
		noise += (v - mean) * (v - mean) / (quiet / 2)
	}
	for _, v := range in[quiet:] {
		peak = max(peak, math.Abs(v))
	}
	return math.Sqrt(noise) + 1e-6, peak, nil
}

func (t take) sweeps(ctx context.Context, pairs int, progress func(float64)) ([]float64, error) {
	s := sweep(sweepSeconds)
	count := 2*pairs + 1
	out := make([][2]float64, leadIn+count*slot+rate/2)
	events := []event{{0, 1}}
	for i := range count {
		speaker := i % (2 * pairs)
		at := leadIn + i*slot
		for k, v := range s {
			out[at+k][speaker%2] = v
		}
		if i > 0 {
			events = append(events, event{at - gap/2, speaker/2 + 1})
		}
	}
	return t.play(ctx, out, events, progress)
}

// play records from just before the first frame until shortly after the last.
func (t take) play(ctx context.Context, frames [][2]float64, events []event, progress func(float64)) ([]float64, error) {
	in, decode, err := openMicrophone(t.mic)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := alsa.OpenLowLatency(t.card, alsa.FormatS32LE, rate, 2)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type recorded struct {
		data []float64
		err  error
	}
	started, done := make(chan struct{}), make(chan recorded, 1)
	go func() {
		var r recorded
		for len(r.data) < len(frames)+rate/4 && ctx.Err() == nil {
			chunk, err := decode()
			if err != nil {
				r.err = fmt.Errorf("recording: %w", err)
				break
			}
			if r.data == nil {
				close(started)
			}
			r.data = append(r.data, chunk...)
		}
		if r.data == nil {
			close(started)
		}
		done <- r
	}()
	<-started
	const chunk = rate / 100
	data := make([]byte, 8*chunk)
	for at := 0; at < len(frames); at += chunk {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		clear(data)
		for i, f := range frames[at:min(at+chunk, len(frames))] {
			for ch, v := range f {
				binary.LittleEndian.PutUint32(data[8*i+4*ch:], uint32(int32(v*(1<<31-1))))
			}
		}
		if underruns, err := out.WriteFrames(data); err != nil {
			return nil, err
		} else if underruns > 0 {
			return nil, errors.New("playback was interrupted; measure again")
		}
		heard := at + chunk - out.Delay()
		for len(events) > 0 && events[0].frame <= heard {
			if err := t.mixer.SetChoice(measureControl, events[0].choice); err != nil {
				return nil, err
			}
			events = events[1:]
		}
		if progress != nil && at%rate == 0 {
			progress(float64(at) / float64(len(frames)))
		}
	}
	out.Drain()
	select {
	case r := <-done:
		return r.data, r.err
	case <-time.After(3 * time.Second):
		return nil, errors.New("the microphone stopped sending")
	}
}

// openMicrophone gives the first channel of a microphone in pieces of 0.1 s.
func openMicrophone(spec string) (*alsa.PCM, func() ([]float64, error), error) {
	var last error
	for _, channels := range []int{1, 2} {
		for _, f := range []struct{ format, size int }{{alsa.FormatS32LE, 4}, {alsa.FormatS243LE, 3}, {alsa.FormatS16LE, 2}} {
			pcm, err := alsa.Open(spec, true, f.format, rate, channels)
			if err != nil {
				last = err
				continue
			}
			data := make([]byte, rate/10*channels*f.size)
			return pcm, func() ([]float64, error) {
				n, err := pcm.ReadFrames(data)
				out := make([]float64, n)
				for i := range out {
					var word [4]byte
					copy(word[4-f.size:], data[i*channels*f.size:][:f.size])
					out[i] = float64(int32(binary.LittleEndian.Uint32(word[:]))) / (1 << 31)
				}
				return out, err
			}, nil
		}
	}
	return nil, nil, fmt.Errorf("the microphone cannot record at %d Hz: %w", rate, last)
}

// apply sets the knobs, which the DSP service then remembers.
func apply(card string, file store) error {
	st := file.read()
	if st.State != "done" || st.Result == nil || len(st.Result.Settings) == 0 {
		return errors.New("there is no finished measurement")
	}
	m, err := alsa.OpenMixer(card)
	if err != nil {
		return err
	}
	type change struct {
		control string
		value   int
	}
	var changes []change
	for _, s := range st.Result.Settings {
		level, err := m.Integer(s.Pair + " Playback Volume")
		if err != nil {
			return err
		}
		delay, err := m.Integer(s.Pair + " Delay")
		if err != nil {
			return err
		}
		if s.Delay < delay.Min || s.Delay > delay.Max {
			return fmt.Errorf("%s needs a delay of %.1f ms, which does not fit", s.Pair, float64(s.Delay)/10)
		}
		// The levels go from -12 to 12 dB, with 0 dB in the middle.
		changes = append(changes, change{s.Pair + " Playback Volume", min(max((level.Min+level.Max)/2+s.Level, level.Min), level.Max)},
			change{s.Pair + " Delay", s.Delay})
	}
	for _, c := range changes {
		if err := m.SetValue(c.control, c.value); err != nil {
			return err
		}
	}
	st.Applied = true
	return file.write(st)
}
