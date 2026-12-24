package main

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
)

const (
	rate = 48000 // of the sweeps and the microphone; the DSP converts

	sweepLow, sweepHigh = 80.0, 12000.0
	sweepSeconds        = 3
	sweepLevel          = 0.5
	gap                 = rate                    // of silence after each sweep
	slot                = sweepSeconds*rate + gap // from one sweep to the next
	leadIn              = rate                    // the DSP hears its input after 150 ms
	early               = rate / 5                // an analysed piece starts this much before its sweep
	points              = 1 << 18                 // of a transform, more than a slot
	minSNR              = 20.0                    // dB
	speedOfSound        = 34.3                    // cm per ms
)

// sweep rises exponentially in frequency and is faded at both ends.
func sweep(seconds int) []float64 {
	n := seconds * rate
	out := make([]float64, n)
	k := math.Log(sweepHigh / sweepLow)
	for i := range out {
		t := float64(i) / float64(n)
		out[i] = sweepLevel * math.Sin(2*math.Pi*sweepLow*float64(seconds)/k*(math.Exp(t*k)-1))
		if edge := min(i, n-1-i); edge < rate/50 {
			out[i] *= 0.5 - 0.5*math.Cos(math.Pi*float64(edge)/(rate/50))
		}
	}
	return out
}

// fft transforms in place; the length is a power of two.
func fft(a []complex128, inverse bool) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	turn := -2 * math.Pi / float64(n)
	if inverse {
		turn = -turn
	}
	roots := make([]complex128, n/2)
	for i := range roots {
		roots[i] = cmplx.Rect(1, turn*float64(i))
	}
	for size := 2; size <= n; size <<= 1 {
		half, step := size/2, n/size
		for at := 0; at < n; at += size {
			for k := range half {
				u, v := a[at+k], a[at+k+half]*roots[k*step]
				a[at+k], a[at+k+half] = u+v, u-v
			}
		}
	}
	if inverse {
		for i := range a {
			a[i] /= complex(float64(n), 0)
		}
	}
}

// response is what one speaker does to the sweep at the microphone.
type response struct {
	spectrum []complex128
	arrival  float64 // samples after the start of the piece
	snr      float64 // dB
}

// band passes frequencies between low and high, with smooth edges a third of an
// octave wide. Without negative frequencies the result's magnitude is an envelope.
func band(h []complex128, low, high float64, envelope bool) []complex128 {
	out := make([]complex128, len(h))
	edge := func(octaves float64) float64 { // 0 below the limit, 1 above
		x := min(max(3*octaves+0.5, 0), 1)
		return 0.5 - 0.5*math.Cos(math.Pi*x)
	}
	for i := 1; i < len(h)/2; i++ {
		f := float64(i) * rate / float64(len(h))
		w := complex(edge(math.Log2(f/low))*edge(math.Log2(high/f)), 0)
		if envelope {
			out[i] = 2 * w * h[i]
		} else {
			out[i], out[len(h)-i] = w*h[i], w*h[len(h)-i]
		}
	}
	fft(out, true)
	return out
}

// respond divides the recording of a sweep by the sweep.
func respond(piece []float64, reference []complex128) response {
	h := make([]complex128, points)
	for i, v := range piece[:min(len(piece), points)] {
		h[i] = complex(v, 0)
	}
	fft(h, false)
	strongest := 0.0
	for _, x := range reference {
		strongest = max(strongest, real(x)*real(x)+imag(x)*imag(x))
	}
	for i, x := range reference {
		h[i] *= cmplx.Conj(x) / complex(real(x)*real(x)+imag(x)*imag(x)+1e-5*strongest, 0)
	}
	r := response{spectrum: h}
	// The first sound, not the loudest reflection: where the envelope passes half of
	// its peak, looking back at most 5 ms.
	env := band(h, 500, 8000, true)
	peak := 0
	for i := range early + rate { // sound cannot take longer
		if cmplx.Abs(env[i]) > cmplx.Abs(env[peak]) {
			peak = i
		}
	}
	top, at := cmplx.Abs(env[peak]), peak
	for i := max(peak-rate/200, 1); i < peak; i++ {
		if cmplx.Abs(env[i]) >= top/2 {
			at = i
			break
		}
	}
	r.arrival = float64(at)
	if at > 0 {
		a, b := cmplx.Abs(env[at-1]), cmplx.Abs(env[at])
		if a < top/2 && b > a {
			r.arrival = float64(at-1) + (top/2-a)/(b-a)
		}
	}
	noise, n := 0.0, 0
	for i := max(at-rate/20, 0); i < at-rate/100; i++ {
		noise += real(env[i])*real(env[i]) + imag(env[i])*imag(env[i])
		n++
	}
	r.snr = 20 * math.Log10(top/math.Sqrt(noise/float64(max(n, 1))+1e-30))
	return r
}

// level is the average between 100 and 1000 Hz, where every octave counts the
// same, in dB.
func (r response) level() float64 {
	sum, n := 0.0, 0
	for f := 100.0; f <= 1000; f *= 1.01 {
		v := cmplx.Abs(r.spectrum[int(f*points/rate)])
		sum += v * v
		n++
	}
	return 10 * math.Log10(sum/float64(n)+1e-30)
}

// polarity compares the first milliseconds of two speakers: 1 if they move the
// same way, -1 if opposite and 0 if that is not clear.
func polarity(a, b response) int {
	x, y := band(a.spectrum, 150, 1500, false), band(b.spectrum, 150, 1500, false)
	most, least := 0.0, 0.0
	for shift := -rate / 1000; shift <= rate/1000; shift++ {
		sum := 0.0
		for i := -rate / 1000; i < rate/200; i++ {
			p, q := int(a.arrival)+i, int(b.arrival)+i+shift
			if p >= 0 && q >= 0 && p < points && q < points {
				sum += real(x[p]) * real(y[q])
			}
		}
		most, least = max(most, sum), min(least, sum)
	}
	switch {
	case most > -1.3*least:
		return 1
	case -least > 1.3*most:
		return -1
	}
	return 0
}

// speaker is one amplifier channel as heard at the microphone.
type speaker struct {
	Pair     string  `json:"pair"`
	Side     string  `json:"side"`
	Delay    float64 `json:"delayMs"` // after the first speaker heard
	Level    float64 `json:"levelDB"` // relative to the loudest
	SNR      float64 `json:"snrDB"`
	Polarity int     `json:"polarity"` // relative to the first speaker listed
}

// setting is what a pair's knobs should be.
type setting struct {
	Pair  string `json:"pair"`
	Delay int    `json:"delay"` // 0.1 ms
	Level int    `json:"level"` // dB
}

type result struct {
	Speakers []speaker `json:"speakers"`
	Settings []setting `json:"settings"`
	RightDB  float64   `json:"rightDB"` // how much louder the right side is
	Notes    []string  `json:"notes"`
}

// analyse takes one uninterrupted recording that starts at the first sweep, at
// most a second late. The pairs play left then right, and the first sweep is
// repeated at the end: the time between those two shows how the microphone's clock
// differs from the sound card's, which easily is a millisecond in this time.
func analyse(recording []float64, pairs []string, progress func(done, of int)) (*result, error) {
	ref := make([]complex128, points)
	for i, v := range sweep(sweepSeconds) {
		ref[i] = complex(v, 0)
	}
	fft(ref, false)
	count := 2*len(pairs) + 1
	heard := make([]response, count)
	for i := range heard {
		from, to := i*slot-early+leadIn, (i+1)*slot-early+leadIn
		if to > len(recording) {
			return nil, errors.New("the recording is too short")
		}
		heard[i] = respond(recording[from:to], ref)
		progress(i+1, count)
	}
	r := &result{}
	var missing []string
	for i, h := range heard[:count-1] {
		s := speaker{Pair: pairs[i/2], Side: []string{"left", "right"}[i%2], SNR: math.Round(h.snr)}
		if h.snr < minSNR {
			missing = append(missing, s.Pair+" "+s.Side)
		}
		r.Speakers = append(r.Speakers, s)
	}
	if len(missing) > 0 {
		return r, fmt.Errorf("not heard clearly: %v. Check that these speakers are connected, move the microphone closer or reduce noise", missing)
	}
	drift := (heard[count-1].arrival - heard[0].arrival) / float64((count-1)*slot)
	if heard[count-1].snr < minSNR || math.Abs(drift) > 1e-3 {
		return r, errors.New("the first sweep sounded different when repeated; keep the microphone still and measure again")
	}
	first, loudest := math.Inf(1), math.Inf(-1)
	for i := range r.Speakers {
		r.Speakers[i].Delay = (heard[i].arrival - drift*float64(i*slot)) * 1000 / rate
		r.Speakers[i].Level = heard[i].level()
		first, loudest = min(first, r.Speakers[i].Delay), max(loudest, r.Speakers[i].Level)
		r.Speakers[i].Polarity = polarity(heard[0], heard[i])
	}
	var delay, power []float64 // by pair
	left, right := 0.0, 0.0
	latest, softest := 0.0, math.Inf(1)
	for i := range r.Speakers {
		s := &r.Speakers[i]
		s.Delay -= first
		s.Level -= loudest
		p := math.Pow(10, s.Level/10)
		if i%2 == 0 {
			delay, power = append(delay, s.Delay/2), append(power, p/2)
			left += p
		} else {
			delay[i/2] += s.Delay / 2
			power[i/2] += p / 2
			right += p
			latest, softest = max(latest, delay[i/2]), min(softest, power[i/2])
		}
	}
	r.RightDB = round1(10 * math.Log10(right/left))
	for i, name := range pairs {
		s := setting{Pair: name, Delay: int(math.Round(10 * (latest - delay[i]))), Level: int(math.Round(10 * math.Log10(softest/power[i])))}
		if s.Level < -12 {
			s.Level = -12
			r.Notes = append(r.Notes, name+" is more than 12 dB louder than another pair, which the level cannot make up for.")
		}
		r.Settings = append(r.Settings, s)
	}
	for i := range r.Speakers {
		s := &r.Speakers[i]
		s.Delay, s.Level = math.Round(100*s.Delay)/100, round1(s.Level)
		switch s.Polarity {
		case -1:
			r.Notes = append(r.Notes, fmt.Sprintf("%s %s seems to be connected the other way round than %s %s: swap its two wires, with the power off.", s.Pair, s.Side, r.Speakers[0].Pair, r.Speakers[0].Side))
		case 0:
			r.Notes = append(r.Notes, fmt.Sprintf("The polarity of %s %s is not clear.", s.Pair, s.Side))
		}
	}
	return r, nil
}

func round1(v float64) float64 { return math.Round(10*v) / 10 }
