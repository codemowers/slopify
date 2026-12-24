package camilla

// Run processes samples, indexed by channel then time, in double
// precision. It is the reference that compiled programs are compared with.
// observe, if set, sees the result of every mixer output and filter, in the
// order of Steps, Channels and Filters.
func (p *Program) Run(in [][]float64, observe func(v float64)) [][]float64 {
	type state struct{ s1, s2 float64 }
	biquads := make([][][]state, len(p.Steps)) // by step, channel, filter
	delays := make([][][][]float64, len(p.Steps))
	for i, s := range p.Steps {
		biquads[i], delays[i] = make([][]state, len(s.Channels)), make([][][]float64, len(s.Channels))
		for k := range s.Channels {
			biquads[i][k] = make([]state, len(s.Filters))
			delays[i][k] = make([][]float64, len(s.Filters))
			for j, f := range s.Filters {
				delays[i][k][j] = make([]float64, f.Delay)
			}
		}
	}
	out := make([][]float64, p.Outputs)
	if len(in) == 0 {
		return out
	}
	for n := range in[0] {
		v := make([]float64, len(in))
		for ch := range in {
			v[ch] = in[ch][n]
		}
		for i, s := range p.Steps {
			if s.Mix != nil {
				next := make([]float64, len(s.Mix))
				for to, gains := range s.Mix {
					for from, g := range gains {
						next[to] += g * v[from]
					}
				}
				v = next
				if observe != nil {
					for _, x := range v {
						observe(x)
					}
				}
			}
			for k, ch := range s.Channels {
				for j, f := range s.Filters {
					x := v[ch]
					switch {
					case f.Biquad != nil:
						b, st := f.Biquad, &biquads[i][k][j]
						y := b.B0*x + st.s1
						st.s1 = b.B1*x - b.A1*y + st.s2
						st.s2 = b.B2*x - b.A2*y
						x = y
					case f.Gain != nil:
						x *= *f.Gain
					case f.Delay > 0:
						line := delays[i][k][j]
						x, line[n%f.Delay] = line[n%f.Delay], x
					}
					v[ch] = x
					if observe != nil {
						observe(x)
					}
				}
			}
		}
		for ch := range out {
			out[ch] = append(out[ch], v[ch])
		}
	}
	return out
}
