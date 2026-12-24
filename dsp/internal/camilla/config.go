// Package camilla reads the processing part of a CamillaDSP configuration
// (https://github.com/HEnquist/camilladsp) and reduces it to a few basic
// operations that can be compiled for other hardware. What it does not support
// is an error, never ignored.
package camilla

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v2"
)

// Program is a configuration for one sample rate: steps applied in order to a
// set of channels.
type Program struct {
	Rate, Inputs, Outputs int
	Steps                 []Step
}

// Step is either a Mix, which replaces all channels, or filters that each of
// Channels passes through in order.
type Step struct {
	Name     string
	Mix      [][]float64 // gain by output, then input channel
	Channels []int
	Filters  []Filter
}

// Filter is exactly one of a biquad, a gain or a delay in samples.
type Filter struct {
	Name   string
	Biquad *Biquad
	Gain   *float64
	Delay  int

	// WithGain designs the filter again with another "gain" in dB. It is nil if
	// the filter has none, or consists of several parts. DB is the configured gain.
	WithGain func(db float64) (Filter, error)
	DB       float64

	// WithFreq designs all parts of the filter again with another "freq" in Hz,
	// which is configured as Freq. It is nil if the filter has none.
	WithFreq func(hz float64) ([]Filter, error)
	Freq     float64

	Loudness *Loudness // set on each part of a Loudness filter
}

// Loudness makes up for ears hearing less bass and treble at low levels. Its boost
// follows the volume, which a Program does not know, so Parse designs the full boost.
type Loudness struct {
	Reference float64 // dB; no boost from this volume up
	// At designs all parts for a share of the boost, 0 to 1: two biquads, and
	// a gain if the filter lowers the middle instead.
	At func(share float64) []Filter
}

// Share is how much of the boost applies at a volume in dB.
func (l Loudness) Share(volume float64) float64 {
	return min(max((l.Reference-volume)/LoudnessRange, 0), 1)
}

// LoudnessRange is how far below the reference the boost is complete, in dB.
const LoudnessRange = 20

type file struct {
	Title       string            `yaml:"title"`
	Description string            `yaml:"description"`
	Devices     map[string]any    `yaml:"devices"`
	Filters     map[string]filter `yaml:"filters"`
	Mixers      map[string]mixer  `yaml:"mixers"`
	Processors  map[string]any    `yaml:"processors"`
	Pipeline    []pipelineStep    `yaml:"pipeline"`
}

type filter struct {
	Type        string `yaml:"type"`
	Description string `yaml:"description"`
	Parameters  params `yaml:"parameters"`
}

type mixer struct {
	Description string   `yaml:"description"`
	Labels      []string `yaml:"labels"`
	Channels    struct {
		In  int `yaml:"in"`
		Out int `yaml:"out"`
	} `yaml:"channels"`
	Mapping []struct {
		Dest    int  `yaml:"dest"`
		Mute    bool `yaml:"mute"`
		Sources []struct {
			Channel  int     `yaml:"channel"`
			Gain     float64 `yaml:"gain"`
			Inverted bool    `yaml:"inverted"`
			Scale    string  `yaml:"scale"`
		} `yaml:"sources"`
	} `yaml:"mapping"`
}

type pipelineStep struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Name        string   `yaml:"name"`
	Names       []string `yaml:"names"`
	Channels    *[]int   `yaml:"channels"`
	Bypassed    bool     `yaml:"bypassed"`
}

// Parse reads a configuration and designs its filters for the given rate. The
// devices section only supplies the rate and channel counts the author expected.
func Parse(data []byte, rate, inputs int) (*Program, error) {
	var f file
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return nil, err
	}
	if rate <= 0 || inputs <= 0 {
		return nil, errors.New("sample rate and input count must be positive")
	}
	designRate, err := deviceInt(f.Devices, "samplerate")
	if err != nil {
		return nil, err
	}
	for _, dev := range []string{"capture", "playback"} {
		section, _ := f.Devices[dev].(map[any]any)
		n, err := deviceInt(section, "channels")
		if err != nil {
			return nil, fmt.Errorf("devices: %s: %w", dev, err)
		}
		if dev == "capture" && n != 0 && n != inputs {
			return nil, fmt.Errorf("devices: capture has %d channels, the hardware %d", n, inputs)
		}
	}
	p := &Program{Rate: rate, Inputs: inputs, Outputs: inputs}
	d := designer{rate: float64(rate), sameRate: designRate == 0 || designRate == rate}
	for i, s := range f.Pipeline {
		if s.Bypassed {
			continue
		}
		where := fmt.Sprintf("pipeline step %d", i+1)
		expand := strings.NewReplacer("$samplerate$", strconv.Itoa(rate), "$channels$", strconv.Itoa(p.Outputs)).Replace
		switch s.Type {
		case "Mixer":
			if s.Names != nil || s.Channels != nil {
				return nil, fmt.Errorf("%s: a mixer takes only a name", where)
			}
			name := expand(s.Name)
			m, ok := f.Mixers[name]
			if !ok {
				return nil, fmt.Errorf("%s: no mixer %q", where, name)
			}
			mix, err := m.matrix(p.Outputs)
			if err != nil {
				return nil, fmt.Errorf("mixer %q: %w", name, err)
			}
			p.Outputs = len(mix)
			p.Steps = append(p.Steps, Step{Name: name, Mix: mix})
		case "Filter":
			if s.Name != "" {
				return nil, fmt.Errorf("%s: a filter step takes names, not name", where)
			}
			var channels []int
			if s.Channels == nil {
				for ch := range p.Outputs {
					channels = append(channels, ch)
				}
			} else {
				channels = slices.Clone(*s.Channels)
			}
			for j, ch := range channels {
				if ch < 0 || ch >= p.Outputs {
					return nil, fmt.Errorf("%s: channel %d does not exist, there are %d", where, ch, p.Outputs)
				}
				if slices.Contains(channels[:j], ch) {
					return nil, fmt.Errorf("%s: channel %d is listed twice", where, ch)
				}
			}
			step := Step{Name: strings.Join(s.Names, ", "), Channels: channels}
			for _, name := range s.Names {
				name = expand(name)
				def, ok := f.Filters[name]
				if !ok {
					return nil, fmt.Errorf("%s: no filter %q", where, name)
				}
				list, err := d.filter(def)
				if err != nil {
					return nil, fmt.Errorf("filter %q: %w", name, err)
				}
				withFreq, freq := d.tunable(name, def)
				for _, one := range list {
					one.Name = name
					one.WithFreq, one.Freq = withFreq, freq
					if len(list) == 1 {
						one.WithGain, one.DB = d.adjustable(name, def)
					}
					step.Filters = append(step.Filters, one)
				}
			}
			if len(step.Filters) > 0 && len(channels) > 0 {
				p.Steps = append(p.Steps, step)
			}
		default:
			return nil, fmt.Errorf("%s: type %q is not supported", where, s.Type)
		}
	}
	section, _ := f.Devices["playback"].(map[any]any)
	if n, _ := deviceInt(section, "channels"); n != 0 && n != p.Outputs {
		return nil, fmt.Errorf("devices: playback has %d channels, the pipeline ends with %d", n, p.Outputs)
	}
	return p, nil
}

func deviceInt[K comparable](section map[K]any, name string) (int, error) {
	var key any = name
	k, ok := key.(K)
	if !ok || section[k] == nil {
		return 0, nil
	}
	n, ok := section[k].(int)
	if !ok || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive whole number", name)
	}
	return n, nil
}

func (m mixer) matrix(inputs int) ([][]float64, error) {
	if m.Channels.In != inputs {
		return nil, fmt.Errorf("expects %d channels, it gets %d", m.Channels.In, inputs)
	}
	if m.Channels.Out < 1 || m.Channels.Out > 64 {
		return nil, fmt.Errorf("%d output channels", m.Channels.Out)
	}
	out := make([][]float64, m.Channels.Out)
	for i := range out {
		out[i] = make([]float64, inputs)
	}
	seen := map[int]bool{}
	for _, to := range m.Mapping {
		if to.Dest < 0 || to.Dest >= len(out) || seen[to.Dest] {
			return nil, fmt.Errorf("output %d is out of range or mapped twice", to.Dest)
		}
		seen[to.Dest] = true
		used := map[int]bool{}
		for _, from := range to.Sources {
			if from.Channel < 0 || from.Channel >= inputs || used[from.Channel] {
				return nil, fmt.Errorf("source %d is out of range or used twice", from.Channel)
			}
			used[from.Channel] = true
			// The default is 0 dB; an explicit linear scale needs a gain.
			g, err := linear(from.Gain, from.Scale, from.Inverted)
			if err != nil {
				return nil, err
			}
			if !to.Mute {
				out[to.Dest][from.Channel] = g
			}
		}
	}
	return out, nil
}

func linear(gain float64, scale string, inverted bool) (float64, error) {
	switch scale {
	case "", "dB":
		if !(math.Abs(gain) <= 150) {
			return 0, fmt.Errorf("gain %g dB is outside ±150", gain)
		}
		gain = math.Pow(10, gain/20)
	case "linear":
		if !(math.Abs(gain) <= 10) {
			return 0, fmt.Errorf("linear gain %g is outside ±10", gain)
		}
	default:
		return 0, fmt.Errorf("unknown gain scale %q", scale)
	}
	if inverted {
		gain = -gain
	}
	return gain, nil
}
