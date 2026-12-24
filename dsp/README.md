# DSP

Runs crossovers, equalisers, volume and delays on the ADAU145x audio DSP of boards such as
the HiFiBerry Beocreate, without SigmaStudio.

| | |
|---|---|
| [`cmd/slopify-dspc`](cmd/slopify-dspc) | Compiles a CamillaDSP configuration; also an assembler, disassembler and emulator. Works on files only. |
| [`cmd/slopify-dsp`](cmd/slopify-dsp) | Loads a compiled image into the DSP's RAM over SPI and runs it as a service with ALSA controls. |
| [`cmd/slopify-room`](cmd/slopify-room) | Measures the speakers with a USB microphone and sets the delay and level of each pair. |
| [`examples`](examples) | Speaker configurations and a program in assembly. |
| [Instruction set](docs/instruction-set.md) | How the DSP is programmed, what that knowledge rests on, chips and image format. |

```sh
go build -o /tmp/ ./dsp/cmd/...
```

The Raspberry Pi [OpenWrt images](../appliance/docs/openwrt.md) include both tools and
the service.

## Compiling a speaker configuration

```sh
slopify-dspc compile examples/two-way.yml                                # does it fit?
slopify-dspc compile -profile beocreate-universal-11.xml -o boot.bin examples/two-way.yml
slopify-dspc compile -o program.s examples/two-way.yml                   # readable assembly
```

`compile` turns the `filters`, `mixers` and `pipeline` sections of a
[CamillaDSP](https://github.com/HEnquist/camilladsp) configuration into a boot
image, so a crossover tuned on a computer can move to the DSP unchanged. It is a
separate implementation, not part of that project. Start with
[`examples/stereo.yml`](examples/stereo.yml) and a small full-range speaker.

| | |
|---|---|
| Boards | `beocreate`: 2 inputs from the Raspberry Pi; channels 0–3 go to outputs A–D as named in HiFiBerry's Universal v11 profile: A and B are the 60 W channels (lower terminals), C and D the 30 W ones (upper), by [HiFiBerry's picture](https://www.hifiberry.com/beocreate/beocreate-doc/beocreate-hardware-documentation/) (check at low volume); 4–5 to S/PDIF; 6–7 and 8–9 to I2S OUT2 and OUT3 on the connector (addresses inferred, untested) |
| Supported | `Gain`, `Delay` (whole samples), every `Biquad` type, `Loudness` (`Main` fader), `BiquadCombo` except `GraphicEqualizer`, mixers, `bypassed` steps |
| Refused | `Conv` (FIR), `DiffEq`, `Volume`, `Limiter`, `Dither`, processors, subsample delay, anything misspelled |

There is no limiter, so nothing protects a driver from too much level.

The compiler adds two things to every input. A 2 Hz high-pass (0.04 dB down at
20 Hz) removes DC. A gate closes while the input has no clock, because the
converter slows down and then holds the last sample when the Raspberry Pi stops
playing. Audio is delayed by 21 ms so that the gate closes on good samples; this
takes 1,025 of the 8,192 words in each bank at 48 kHz. The converter reports the clock about 150 ms
after playback starts, so that much is lost after a pause. The S/PDIF output is silent.

Filters are designed for the [rate the DSP runs at](#sample-rate). The `devices`
section is only checked for channel counts. Where 8.24 coefficients would change a
low-frequency filter by more than 0.1 dB, the compiler uses two words for each, at
about 32 more instructions. It refuses what does not fit in memory or time, and
gains that could overflow inside. Outputs clip at full scale.

`boot.controls.json` lists the data memory addresses of `volume` (linear, starts
at -20 dB or `-volume`) and `mute` (starts at 0, or 1 with `-mute`). Addresses
belong to that image only. Changes glide over about 0.1 seconds.

A crossover like the example uses 665 of 6,144 instructions per sample; each
biquad costs about 26, plus 9 words of data memory.

Without `-profile` the image only sets the sample rate, no other clock or routing. `slopify-dsp` can
load it into a DSP that started from its EEPROM; never write it to an EEPROM.
[`slopify-dsp serve`](#running-it) runs an image with ALSA controls for all three.
Compiling takes 1 to 5 seconds on a Raspberry Pi 3 at 600 MHz, longest at high rates with
knobs and delays.

### Sample rate

`-rate` is 48000 (default, or the profile's), 96000 or 192000. The board's
converters bring every input to that rate, so it need not match the music.

| | 48 kHz | 96 kHz | 192 kHz |
|---|---|---|---|
| Instructions per sample (the stereo example needs 1,069, more with knobs and delays) | 6,144 | 3,072 | 1,536 |
| S/PDIF output | yes | yes | off: the chip's limit is 96 kHz |

The image sets the rate of the core, the converters for the Raspberry Pi and S/PDIF,
and all output ports. 48 and 96 kHz are in use. At 96 kHz levels, loudness boost
and delays were measured inside the DSP with the amplifiers muted. **192 kHz has not been tried on a board.**

### Knobs

`-knob bass=-10:10` makes the gain of the filter named `bass` adjustable while
playing. The filter must be a single biquad or gain with a `gain` in whole dB. The
configuration stays plain CamillaDSP. `boot.controls.json` lists the filter's
coefficients at every dB: write one row to the knob's address, and the DSP moves
to it gradually. Overflow is checked with all knobs at their highest and lowest.

### Loudness

Ears hear less bass and treble at low levels. CamillaDSP's `Loudness` filter raises
both as the volume falls: nothing from `reference_level` up, all of `low_boost`
(below 70 Hz) and `high_boost` (above 3.5 kHz) from 20 dB below it. The right
reference depends on the speaker and amplifier: set it to the volume where the
music sounds balanced without help.

It needs no `-knob`. The image starts with the boost for `-volume`, and
`slopify-dsp serve` then follows its volume control and adds a knob from 0 (off)
to 10 (as configured). Together with the bass knob turned up it can reach the
limiter, 12 dB over full scale before the volume.

### Crossover selector

`-crossover bass_only,no_bass=40:200` gives the named filters one frequency that can
change while playing, in steps of 5 Hz, or takes them all out. `slopify-dsp serve`
shows it as `Crossover`: `Off`, `40 Hz` … `200 Hz`.
[`examples/stereo-bass.yml`](examples/stereo-bass.yml) uses it to send the bass to the
60 W outputs of a Beocreate. Filters must have the same `freq`. The example fits at 48 and 96 kHz,
not at 192 kHz.

### Output levels

`-output-levels` adds a level of ±12 dB for each pair of outputs in use: `Speaker AB`,
`Speaker CD`, `SPDIF`, `I2S2` and `I2S3`. They apply with the volume, after the limiter.

`-balance` adds `Balance`: positive values turn the left input down by up to 12 dB,
negative ones the right. It never boosts, and every output follows it.

### Output delays

`-output-delays` adds a delay in steps of 0.1 ms (3.4 cm of distance) for each pair of outputs in use, to line up the
speakers with equipment on S/PDIF or I2S. All pairs read the same buffer, one line
for each channel before the last mixer, divided over both memory banks. It takes
all memory that is left: the compiler prints the longest delay. `-memory` allows more
than the 8,192 words a bank that every ADAU1451 has. Changing a delay fades that
output out and in, in about 10 ms.

## Measuring the speakers

`slopify-room measure -mic <card>` stops the player, plays rising tones from one
speaker at a time and records them with a USB microphone where you listen. All of it
is one recording, with the first tone repeated at the end, because the microphone's
clock differs from the sound card's by more than the 0.1 ms it looks for. It chooses a
volume from -45 to -20 dB by itself, and puts back the volume afterwards. The result is
the delay and level that line up the two pairs, plus warnings about reversed wires;
`slopify-room apply` sets the knobs. OpenWrt has it in the Slopify page under Speaker setup.

It uses the `Measure` control of `slopify-dsp serve`, which plays one pair without
crossover, tone, loudness, balance and delays. **Tried only on simulated rooms so far,** and on
a board without a microphone. It does not correct the room's response.

## Running it

`slopify-dsp` loads an image into RAM over SPI and reads data memory
back. It never writes the EEPROM, so a power cycle restores the old program. The
DSP must have started from its EEPROM first, which sets up the clock. When checking a program, keep the
amplifier muted and speakers disconnected. The Pi
[OpenWrt images](../appliance/docs/openwrt.md) have both tools.

- **SPI** is the exact test: a probe program stores results in data memory,
  which is read back and compared with `run`.
- **I2S capture** tests a whole signal path. HiFiBerry's
  [DAC+ DSP recording guide](https://www.hifiberry.com/docs/software/using-the-dac-dsp-to-record-audio-from-s-pdif/)
  returns audio to the Pi on SDATA_OUT3 with `dtoverlay=hifiberry-dacplusdsp`.
  On the Beocreate that signal is on
  [expansion pin 18](https://hifiberry.com/beocreate/beocreate-doc/beocreate-gpios);
  whether it also reaches the Pi's GPIO20 is unverified. The Pi input passes
  through a sample rate converter, so results are not bit-exact.

## Tests

Compiled programs run in the emulator against a floating-point reference. With
`SLOPIFY_CAMILLADSP` naming a CamillaDSP executable (4.1.3 was used), the same
configuration of 26 filters also runs there: the reference differs by less than
1e-13, the emulated DSP program by about 1e-6 of full scale.

Published programs have mixed licences and are not included. The filter, spacing,
round-trip and whole-program checks need a local collection of `.prog.bin` files,
with `.dm0.bin` and `.dm1.bin` beside them. `SLOPIFY_DSP_SAMPLES` sets how
many samples each program runs (480 by default).

`SLOPIFY_DSP_PROFILES` is a tree of profile XML files whose boot images are
rebuilt and compared.

```sh
SLOPIFY_DSP_CORPUS=/path/to/programs SLOPIFY_DSP_PROFILES=/path/to/profiles \
  go test ./dsp/...
```
