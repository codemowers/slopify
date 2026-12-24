package camilla

import (
	"fmt"
	"maps"
	"math"
	"math/cmplx"
	"slices"
	"strings"
)

// Biquad is y = B0·x + B1·x₁ + B2·x₂ − A1·y₁ − A2·y₂.
type Biquad struct{ B0, B1, B2, A1, A2 float64 }

// Response is the complex gain at a frequency relative to the sample rate.
func (b Biquad) Response(f float64) complex128 {
	z := cmplx.Exp(complex(0, -2*math.Pi*f))
	r := func(v float64) complex128 { return complex(v, 0) }
	return (r(b.B0) + z*(r(b.B1)+z*r(b.B2))) / (1 + z*(r(b.A1)+z*r(b.A2)))
}

// Stable reports whether both poles are inside the unit circle.
func (b Biquad) Stable() bool { return math.Abs(b.A2) < 1 && math.Abs(b.A1) < 1+b.A2 }

type params map[string]any

// reader takes values out of params, so that whatever remains is an error.
type reader struct {
	p   params
	err error
}

func (r *reader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, args...)
	}
}

func (r *reader) has(name string) bool { return r.p[name] != nil }

func (r *reader) opt(name string, def float64) float64 {
	v := r.p[name]
	delete(r.p, name)
	switch v := v.(type) {
	case nil:
		return def
	case int:
		return float64(v)
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v
		}
	}
	r.fail("%s must be a number", name)
	return def
}

func (r *reader) num(name string) float64 {
	if !r.has(name) {
		r.fail("%s is missing", name)
	}
	return r.opt(name, 0)
}

func (r *reader) positive(name string) float64 {
	v := r.num(name)
	if v <= 0 {
		r.fail("%s must be above 0", name)
	}
	return v
}

func (r *reader) text(name string) string {
	v := r.p[name]
	delete(r.p, name)
	s, ok := v.(string)
	if v != nil && !ok {
		r.fail("%s must be text", name)
	}
	return s
}

func (r *reader) flag(name string) bool {
	v := r.p[name]
	delete(r.p, name)
	b, ok := v.(bool)
	if v != nil && !ok {
		r.fail("%s must be true or false", name)
	}
	return b
}

func (r *reader) finish() error {
	for _, name := range slices.Sorted(maps.Keys(r.p)) {
		if r.p[name] != nil {
			r.fail("%s is not supported here", name)
		}
	}
	return r.err
}

type designer struct {
	rate     float64
	sameRate bool // the configuration was written for this sample rate
}

func (d designer) adjustable(name string, f filter) (func(float64) (Filter, error), float64) {
	r := reader{p: maps.Clone(f.Parameters)}
	if !r.has("gain") || r.text("scale") == "linear" {
		return nil, 0
	}
	return func(db float64) (Filter, error) {
		g := f
		g.Parameters = maps.Clone(f.Parameters)
		g.Parameters["gain"] = db
		list, err := d.filter(g)
		if err != nil {
			return Filter{}, err
		}
		list[0].Name = name
		return list[0], nil
	}, r.num("gain")
}

func (d designer) tunable(name string, f filter) (func(float64) ([]Filter, error), float64) {
	r := reader{p: maps.Clone(f.Parameters)}
	if !r.has("freq") {
		return nil, 0
	}
	return func(hz float64) ([]Filter, error) {
		g := f
		g.Parameters = maps.Clone(f.Parameters)
		g.Parameters["freq"] = hz
		list, err := d.filter(g)
		for i := range list {
			list[i].Name = name
		}
		return list, err
	}, r.num("freq")
}

func (d designer) filter(f filter) ([]Filter, error) {
	r := &reader{p: maps.Clone(f.Parameters)}
	if r.p == nil {
		r.p = params{}
	}
	var out []Filter
	switch f.Type {
	case "Gain":
		g, scale, inverted := r.num("gain"), r.text("scale"), r.flag("inverted")
		v, err := linear(g, scale, inverted)
		if err != nil {
			r.fail("%w", err)
		}
		if r.flag("mute") {
			v = 0
		}
		out = []Filter{{Gain: &v}}
	case "Delay":
		n := r.num("delay")
		switch unit := r.text("unit"); unit {
		case "", "ms":
			n *= d.rate / 1000
		case "us":
			n *= d.rate / 1e6
		case "mm":
			n *= d.rate / 343000
		case "samples":
			if !d.sameRate {
				r.fail("a delay in samples needs the sample rate it was written for")
			}
		default:
			r.fail("unknown unit %q", unit)
		}
		if r.flag("subsample") {
			r.fail("subsample delay is not supported")
		}
		if !(n >= 0 && n < 1<<24) {
			r.fail("delay is negative or too long")
			n = 0
		}
		out = []Filter{{Delay: int(math.Round(n))}}
	case "Biquad":
		b := d.biquad(r)
		out = []Filter{{Biquad: &b}}
	case "BiquadCombo":
		for _, b := range d.combo(r) {
			out = append(out, Filter{Biquad: &b})
		}
	case "Loudness":
		out = d.loudness(r)
	default:
		return nil, fmt.Errorf("type %q is not supported", f.Type)
	}
	if err := r.finish(); err != nil {
		return nil, err
	}
	for _, one := range out {
		if one.Biquad != nil && !one.Biquad.Stable() {
			return nil, fmt.Errorf("unstable biquad %+v", *one.Biquad)
		}
	}
	return out, nil
}

func (d designer) freq(r *reader, name string) float64 {
	f := r.positive(name)
	if f >= d.rate/2 {
		r.fail("%s %g Hz is not below half the sample rate of %g Hz", name, f, d.rate)
	}
	return f
}

func normalize(a0, a1, a2, b0, b1, b2 float64) Biquad {
	return Biquad{b0 / a0, b1 / a0, b2 / a0, a1 / a0, a2 / a0}
}

// biquad uses the same definitions as CamillaDSP, mostly the Audio EQ Cookbook.
func (d designer) biquad(r *reader) Biquad {
	kind := r.text("type")
	switch kind {
	case "Free":
		if !d.sameRate {
			r.fail("free coefficients need the sample rate they were written for")
		}
		return Biquad{r.num("b0"), r.num("b1"), r.num("b2"), r.num("a1"), r.num("a2")}
	case "LinkwitzTransform":
		w := func(name string) float64 { return 2 * math.Pi * d.freq(r, name) }
		act, target := w("freq_act"), w("freq_target")
		d0, d1 := act*act, act/r.positive("q_act")
		c0, c1 := target*target, target/r.positive("q_target")
		mid := (act + target) / 2
		g := mid / math.Tan(mid/2/d.rate)
		return normalize(c0+g*c1+g*g, 2*(c0-g*g), c0-g*c1+g*g, d0+g*d1+g*g, 2*(d0-g*g), d0-g*d1+g*g)
	case "GeneralNotch":
		z := math.Pow(math.Tan(math.Pi*d.freq(r, "freq_z")/d.rate), 2)
		tp := math.Tan(math.Pi * d.freq(r, "freq_p") / d.rate)
		p, alpha := tp*tp, tp/r.positive("q_p")
		g := 1.0
		if r.flag("normalize_at_dc") {
			g = p / z
		}
		return normalize(1+alpha+p, 2*(p-1), 1-alpha+p, g*(1+z), 2*g*(z-1), g*(1+z))
	}

	w := 2 * math.Pi * d.freq(r, "freq") / d.rate
	if r.err != nil {
		return Biquad{}
	}
	sn, cs, tn := math.Sin(w), math.Cos(w), math.Tan(w/2)
	byQ := func() float64 { return sn / (2 * r.positive("q")) }
	byWidth := func() float64 {
		if !r.has("bandwidth") {
			return byQ()
		}
		if r.has("q") {
			r.fail("give q or bandwidth, not both")
		}
		return sn * math.Sinh(math.Ln2/2*r.positive("bandwidth")*w/sn)
	}
	amp := func() float64 {
		g := r.num("gain")
		if math.Abs(g) > 100 {
			r.fail("gain %g dB is too large", g)
		}
		return math.Pow(10, g/40)
	}
	switch kind {
	case "Lowpass":
		a := byQ()
		return normalize(1+a, -2*cs, 1-a, (1-cs)/2, 1-cs, (1-cs)/2)
	case "Highpass":
		a := byQ()
		return normalize(1+a, -2*cs, 1-a, (1+cs)/2, -(1 + cs), (1+cs)/2)
	case "LowpassFO":
		return normalize(1+tn, tn-1, 0, tn, tn, 0)
	case "HighpassFO":
		return normalize(1+tn, tn-1, 0, 1, -1, 0)
	case "Peaking":
		g, a := amp(), byWidth()
		return normalize(1+a/g, -2*cs, 1-a/g, 1+a*g, -2*cs, 1-a*g)
	case "Notch":
		a := byWidth()
		return normalize(1+a, -2*cs, 1-a, 1, -2*cs, 1)
	case "Bandpass":
		a := byWidth()
		return normalize(1+a, -2*cs, 1-a, a, 0, -a)
	case "Allpass":
		a := byWidth()
		return normalize(1+a, -2*cs, 1-a, 1-a, -2*cs, 1+a)
	case "AllpassFO":
		return normalize(tn+1, tn-1, 0, tn-1, tn+1, 0)
	case "Lowshelf", "Highshelf":
		g := amp()
		var beta float64
		if r.has("slope") {
			if r.has("q") {
				r.fail("give q or slope, not both")
			}
			slope := r.positive("slope")
			if slope > 12 {
				r.fail("slope must be at most 12 dB per octave")
			}
			beta = sn * math.Sqrt(g) * math.Sqrt((g+1/g)*(12/slope-1)+2)
		} else {
			beta = sn * math.Sqrt(g) / r.positive("q")
		}
		if kind == "Highshelf" {
			cs = -cs
		}
		b := normalize((g+1)+(g-1)*cs+beta, -2*((g-1)+(g+1)*cs), (g+1)+(g-1)*cs-beta,
			g*((g+1)-(g-1)*cs+beta), 2*g*((g-1)-(g+1)*cs), g*((g+1)-(g-1)*cs-beta))
		if kind == "Highshelf" {
			b.A1, b.B1 = -b.A1, -b.B1
		}
		return b
	case "LowshelfFO":
		g := amp()
		return normalize(tn+g, tn-g, 0, g*g*tn+g, g*g*tn-g, 0)
	case "HighshelfFO":
		g := amp()
		return normalize(g*tn+1, g*tn-1, 0, g*tn+g*g, g*tn-g*g, 0)
	}
	r.fail("biquad type %q is not supported", kind)
	return Biquad{}
}

// loudness uses the same shelves as CamillaDSP.
func (d designer) loudness(r *reader) []Filter {
	if fader := r.text("fader"); fader != "" && fader != "Main" {
		r.fail("fader %q is not supported, only Main", fader)
	}
	l := &Loudness{Reference: r.num("reference_level")}
	low, high := r.opt("low_boost", 10), r.opt("high_boost", 10)
	attenuate := r.flag("attenuate_mid")
	if l.Reference < -100 || l.Reference > 20 {
		r.fail("reference_level must be from -100 to 20 dB")
	}
	if low < 0 || low > 20 || high < 0 || high > 20 {
		r.fail("low_boost and high_boost must be from 0 to 20 dB")
	}
	if d.rate <= 7000 {
		r.fail("needs a sample rate above 7 kHz")
	}
	if r.err != nil {
		return nil
	}
	l.At = func(share float64) []Filter {
		h := d.make("Highshelf", params{"freq": 3500.0, "slope": 12.0, "gain": share * high})
		b := d.make("Lowshelf", params{"freq": 70.0, "slope": 12.0, "gain": share * low})
		out := []Filter{{Biquad: &h, Loudness: l}, {Biquad: &b, Loudness: l}}
		if attenuate {
			g := math.Pow(10, -share*max(low, high)/20)
			out = append(out, Filter{Gain: &g, Loudness: l})
		}
		return out
	}
	return l.At(1)
}

// make designs one biquad from fixed parameters.
func (d designer) make(kind string, p params) Biquad {
	r := &reader{p: p}
	p["type"] = kind
	return d.biquad(r)
}

func butterworth(order int) (q []float64) {
	for n := range order / 2 {
		q = append(q, 1/(2*math.Sin(math.Pi/float64(order)*(float64(n)+0.5))))
	}
	if order%2 == 1 {
		q = append(q, 0) // first order
	}
	return q
}

func (d designer) combo(r *reader) (out []Biquad) {
	kind := r.text("type")
	switch kind {
	case "ButterworthLowpass", "ButterworthHighpass", "LinkwitzRileyLowpass", "LinkwitzRileyHighpass":
		f, order := d.freq(r, "freq"), r.num("order")
		if order < 1 || order > 64 || order != math.Trunc(order) {
			r.fail("order must be a whole number from 1 to 64")
		}
		n := int(order)
		linkwitz := strings.HasPrefix(kind, "Linkwitz")
		if linkwitz && n%2 == 1 {
			r.fail("a Linkwitz-Riley order must be even")
		}
		if r.err != nil {
			return nil
		}
		var q []float64
		if linkwitz { // two Butterworth filters of half the order
			q = butterworth(n / 2)
			if n%4 == 0 {
				q = append(q, q...)
			} else {
				q = q[:len(q)-1]
				q = append(append(q, q...), 0.5)
			}
		} else {
			q = butterworth(n)
		}
		pass := "Lowpass"
		if strings.HasSuffix(kind, "Highpass") {
			pass = "Highpass"
		}
		for _, q := range q {
			if q == 0 {
				out = append(out, d.make(pass+"FO", params{"freq": f}))
			} else {
				out = append(out, d.make(pass, params{"freq": f, "q": q}))
			}
		}
	case "Tilt":
		g := r.num("gain")
		if math.Abs(g) > 100 {
			r.fail("gain %g dB is too large", g)
		}
		if d.rate <= 7000 {
			r.fail("needs a sample rate above 7 kHz")
		}
		if r.err != nil {
			return nil
		}
		out = append(out, d.make("Lowshelf", params{"freq": 110.0, "q": 0.35, "gain": -g / 2}),
			d.make("Highshelf", params{"freq": 3500.0, "q": 0.35, "gain": g / 2}))
	case "FivePointPeq":
		for i, band := range []string{"ls", "p1", "p2", "p3", "hs"} {
			f, g, q := d.freq(r, "f"+band), r.num("g"+band), r.positive("q"+band)
			if math.Abs(g) > 100 {
				r.fail("gain %g dB is too large", g)
			}
			if r.err != nil {
				return nil
			}
			out = append(out, d.make([]string{"Lowshelf", "Peaking", "Peaking", "Peaking", "Highshelf"}[i],
				params{"freq": f, "gain": g, "q": q}))
		}
	default:
		r.fail("biquad combination %q is not supported", kind)
	}
	return out
}
