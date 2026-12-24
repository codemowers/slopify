# SigmaDSP instruction set

`slopify-dspc` reads, writes and emulates program memory for Analog Devices ADAU145x/146x
DSPs, such as the ADAU1451 on the HiFiBerry Beocreate, DAC+ DSP and DSP add-on. Analog Devices does not
document this instruction set. Everything here was inferred by comparing
published SigmaStudio exports, and partly checked on a [real DSP](#on-hardware).
The tool only works on files and never talks to a DSP.

```sh
go build -o /tmp/slopify-dspc ./dsp/cmd/slopify-dspc
slopify-dspc disasm -o profile.s profile.xml   # SigmaStudio/HiFiBerry XML, or raw .bin
slopify-dspc asm -o program.bin program.s      # also program.dm0.bin / .dm1.bin
slopify-dspc run -impulse 0xfc30=0.5 dsp/examples/biquad.s
slopify-dspc verify directory/                 # disassemble, reassemble, compare
```

`run` prints the audio output registers as CSV, one row per sample, and stops at
any instruction it does not understand.

```sh
slopify-dspc image -o boot.bin -profile beocreate-universal-11.xml program.s
```

`image` writes a [self-boot EEPROM image](#boot-eeprom-image) with your program
and the clock and routing registers of an existing profile for the same board.
It does not check that the program suits that routing or sample rate. `-chip`
(`adau1450`, `adau1451`, `adau1452`; default `adau1451`) limits data memory in
`image` and `run`.

Data memory is random after power-on except for the words an image sets, so a
program must clear its own history, as the example does.

## Writing a program

[`examples/biquad.s`](../examples/biquad.s) is a complete stereo program: startup,
sample loop, history buffer, one filter per channel and volume.

- `x0`–`x7`, `y0`–`y7`: 64-bit accumulators, 8.24 values with 32 more fraction
  bits. `m0`–`m7`, `n0`–`n7`: 32-bit multiplier inputs. `a0`–`a15`: pointers,
  optionally circular. `i0`–`i7`: index registers, each for the
  pointer of the same number.
- DM0 starts at `0x0000` and DM1 at `0x6000`. The emulator allows 20,480 words in
  each, as on the ADAU1452; the ADAU1451 has less (see [Chips](#chips)).
  Parameters are normally in DM0 and signal history in DM1.
- Audio is 8.24. `1.0` with a decimal point assembles to `0x01000000`.
- `.equ name, value`, `.dm0 offset, values...`, `.dm1 offset, values...`.
- `mul x0, m0, n0`; `add`, `sub`, `copy`, `neg`, `and`, `or`, `xor`, with
  operands such as `abs(x1)`, `x1<<5` or `one`. The suffix `.f` also sets the
  flag, `.t` and `cmp` only set it. `mov.lt x0, x1` (also `zero`, `one`) moves
  on the flag.
- There are two flags, one for operations on `x` and one for `y`. `test.lt`
  (`test.y.lt`) turns a flag into the predicate for `if` and `else`.
- `loop 7, end` runs the instructions before `end` 7 times; `loopr 0x02, end`
  takes the count from the integer part of `x2`.
- `mac` does a sum of products, one register addition and two memory accesses at
  once: `mac x1=dot2.m2.n4, x0+=y0, n0:3=dm0[a1]+5, m4:4=dm1[a0+0]`. All parts
  read the registers as they were before the instruction. `]+5` moves the
  pointer afterwards, by -15 to 15 or `i0`.
- `mov.4 [0xfd84], dm1[a7]+4` copies up to four words between memories.
- Short instructions with an absolute address reach DM1 through a flag bit of the
  register code (`ld.c r0x01, [0x0020]` reads DM1 word 32).
- In `ld.5 r0x0c, [a14+0x02].1`, register numbers are raw. For `.5`, `r0x0c`–
  `r0x0f` with `.0`/`.1` are `x0`–`x7`; add `0x20` for `y`. For `.6`, the low two
  bits and `.0`/`.1` pick `m0`–`m7`, `0x10` picks `n`, and bits 3:2 are the word
  count minus one.

The assembler warns when a result is used one instruction too early.

## On hardware

Tried on a Beocreate (ADAU1451) with a Raspberry Pi 3B+, reading results from
data memory over SPI. The stereo example has also been heard through one amplifier
output; the other three have not been tried with a speaker.

- Universal v11 and compiled programs load, verify and run without a core panic.
- Test tones at 44.1, 48, 96 and 192 kHz arrive on the expected channels, with
  crossover levels within the error of the measurement (under 1 dB). Volume and
  mute work while playing.
- After stopping at full volume, outputs fell below 0.0001 of full scale within
  0.4 seconds, and to 1 LSB or so within a second.
- `cmp` with `mov` was tried for all six conditions around zero. This corrected
  `lt`/`le` and `gt`/`ge`, which were swapped. `test` with `if` and
  `else` was checked for -1, 0 and 1.

## Evidence

58 unique published programs (36,376 instructions) reassemble to identical words,
which shows only that the text is lossless. 99.0% of the instructions have an
identified operation and operands. The rest are `sys` control words, the branch
that waits for the next sample, and two unknown moves.

55 also run in the emulator with their own data memory: 4,800 samples of
noise, then silence, without an unknown instruction, a pointer outside memory, more
than the 6,144 instructions that fit in a 48 kHz sample, or an output that runs
away. Levels are plausible, not compared with a real DSP. Three programs give no
sound: two only drive a GPIO pin from a control input, and one is stored with its volumes
at -151 dB (it passes audio when they are raised). Several others are stored
turned down or muted. Of the three that do not run, two were published without their
data memory; one of those also has the unknown moves `alu 0x00b422` and `0x00bc23`. The
third, for an ADAU1466, reads address 0x10000cd in its first sample since the conditions
were corrected to what an ADAU1451 does; it ran with the earlier guess. Unexplained.

The last five programs were collected after the rest was decoded, as a check on
unseen code. None ran at first: the three from freeDSP Aurora needed one more
offset bit in `ldl`/`stl`, for frames over 16K words. Expect such gaps in other
new programs.

| Finding | Evidence |
|---|---|
| `mac`, `mul`, `add`, pointers | Published 16-section single-precision and 6-section double-precision cascades match the biquad equation for every coefficient. A published 4,000-tap FIR matches the sum of products bit for bit. |
| Coefficient order b2, b1, b0, a2, a1 | the same test, one coefficient at a time |
| `loop` count is the field itself | field 7 covers exactly 16 sections, two per pass and two outside the loop |
| 32/64-bit length | first word `11…`, second `10…`: 10,743 pairs, no exceptions |
| `if` / `else`, `test`, `mov.cc`, `cmp` | complementary pairs after compares; limiter, mute and selector code |
| `li`, `ldi`, absolute loads and stores | named parameters and registers in SigmaStudio exports |
| `sub.f`, `pld`, powers | the bass boost's `2x⁶` limiter: a stored 12.0 is `2·1.348⁶`, matching the stored knee |
| DM1 flag bit of absolute addresses | every such access in the programs with matching symbol files hits a DM1-only parameter |
| Negative pointer steps | a coefficient fade reads 16 words, steps back 15 and 1, and writes 16; any other reading overwrites the filters behind the table |
| Biquads with gliding coefficients | stored targets are the named low- and high-pass filters, and the running filters stay stable with them |
| Sine table at `0xc000`, amplitude 1.0 | generators index 2,048 entries; outputs peak at the stored gain of 1.0, or 31.6 (+30 dB) in another program |
| Logarithm at `0xfd20` | compressors and level meters use it; its offset (1.0 gives -8) is inferred from the 56 they add |
| 15-bit `ldl`/`stl` offsets | 235 cases in three programs; offsets run on without a gap when the low byte wraps |
| `move aN.base`, `aN.len` | one program copies all three parts of `a14` to `a0`, then stores to the frame slot after the last one it used |
| Beocreate inputs: Pi at `0xfc30`, S/PDIF at `0xfc3e` | Universal v11 applies its named Pi and S/PDIF volume limits to these pairs; its profile routes the serial input to converter 0 and S/PDIF to converter 7 |
| `stp.4` writes four words, the last one 0 | on a Beocreate it cleared the word after a three-word block every sample; published programs keep the block at a multiple of four |
| `0xffc1` holds where each sample starts | in all 106 exports, the second instruction after the branch that waits; with another address a Beocreate never ran the sample code |
| Offset `0x80` is the index of the same pointer (`a2` with `i2`) | every index load in the published programs is followed by a use with that pointer; reading through `a14` with `i0` loaded, a Beocreate used 0 |
| Bank sizes | SigmaStudio build logs for the ADAU1452 |

The emulator does not validate itself. These are assumptions:

- rounding, saturation and wrap-around;
- the gliding volume unit at `0xfd80` reaches its target at once;
- `0xfd10` is a square root (one program uses it);
- the addition inside `pld`, seen once;
- `stp.1` stores a pointer's base or length. Both are always zero where it is used,
  and the emulator stops if they differ.

Spacing in SigmaStudio's own code, on which the warnings are based. These pairs
are never adjacent in the samples:

| Result | Used by | Cases |
|---|---|---|
| `mul` | store, `mul`, `mac` addition (`add` directly after is common) | 500 |
| `ldp`, `ldx`, `move` | an address using that register | 495 |
| `test` or predicate load | `if` / `else` | 855 |
| `loopr` count, compare before `br 0x09`, shift amount | | 173 |

Still unknown: what `sys 0x02` and `0x03` do (they surround control-register
access, and the emulator ignores them), the startup registers, most of the read-only
constants, encodings that no published program uses, and what happens in the
instructions after a branch (the example leaves two `nop`s).

## Chips

From the [ADAU1450/1451/1452 datasheet](https://www.analog.com/media/en/technical-documentation/data-sheets/ADAU1452_1451_1450.pdf).
A program written for one can be too large for another.

| Chip | Data memory | Program memory | Clock | Sample rate converters, S/PDIF |
|---|---|---|---|---|
| ADAU1452 | 40K words | 8K words | 294.912 MHz | 8 stereo, yes |
| ADAU1451 | 16K words | 8K words | 294.912 MHz | 8 stereo, yes |
| ADAU1450 | 8K words | 8K words | 147.456 MHz | none, no |

Revision C contradicts itself: the text gives the ADAU1451 16K data words in
total, its memory map 16,384 in each bank (likewise 8K and 8,192 on the
ADAU1450). `-chip` uses the smaller figure, 8,192 per bank: three published
ADAU1451 programs fill both banks to between 7,876 and 8,152 words, and none
goes past 8,192.

On one Beocreate, written over SPI, both banks held different values at seven
places up to word 20,478 at the same time, as on an ADAU1452. That is one chip, and
only access from outside: whether programs can use it all is not tested, and
Analog Devices promises less. The limit therefore stays at 8,192.

The Beocreate's EEPROM size is not known, only that it holds the 9,460-byte image.

The program has 6,144 instructions per sample at 48 kHz, 3,072 at 96 kHz and
1,536 at 192 kHz (half on the ADAU1450).

### HiFiBerry profiles

Read from the XML files in [hifiberry/dspprofiles](https://github.com/hifiberry/dspprofiles):

| | DSP add-on (Amp4, Amp100) | DAC+ DSP | Beocreate |
|---|---|---|---|
| Profile | `dsp-addon-96-15` | `dacdsp-15` | `beocreate-universal-11` |
| Core rate (`START_PULSE`) | 96 kHz; community 192 kHz version | 48 kHz | 48 kHz |
| Output word length (`SERIAL_BYTE_x_0` bits 6:5) | 32 bits | 32 bits | 24 bits |
| Boot image used | 6,928 bytes | 7,208 bytes | 9,460 bytes |

Audio passes a sample rate converter before the program and, on the add-on and
DAC+ DSP, another after it. Parameter addresses move between versions (volume is
57 in add-on v15 and 61 in its 192 kHz version): take them from the profile's
metadata, never hard-code them.

### Boot EEPROM image

All numbers are big-endian. All 35 different images in the collected profiles
are rebuilt byte for byte from this layout:

- 16-byte header: `0xaa`, 3-byte address of the first block (16), boot settings.
- Blocks: flags (`0x80` on the last), memory (0 DM0, 1 DM1, 2 program), 16-bit
  address, 16-bit length in words, two zero bytes, then the words. Registers
  (from `0xf000`) use memory 0, one 16-bit register per word.
- 8-byte sum of all 32-bit words before it, then padding.

### Other hardware

Useful as sources of programs, or as boards to test on. Claims are the projects' own.

| Hardware | Chip | Notes |
|---|---|---|
| Control4 EA-3, EA-5 | ADAU1451 (two in the EA-5) | [openHC](https://github.com/The1TrueJoe/openHC) loads it from Linux with the kernel's `sigmadsp` code and exposes its settings as ALSA controls |
| Tesla Model 3 premium amplifier | ADAU1452 | [reverse engineering](https://github.com/doitaljosh/tesla-model3-premium-amp-re) |
| USEN BSP-01T soundbar | ADAU1452 | [firmware](https://github.com/decdream08/USEN_BSP-01T) |
| freeDSP Aurora | ADAU1452 | [open hardware](https://github.com/freeDSP/freeDSP-aurora), 8 in/8 out, with programs |
| OHDSP DSP-ADAU1452, uDSP | ADAU1450/1451/1452 | [open](https://github.com/ohdsp/DSP-ADAU1452) [hardware](https://github.com/ohdsp/uDSP) |
| Chime | ADAU1451 | [ESP32 speaker](https://github.com/branzhu/chime-dsp-audio) with TAS5825M amplifiers |

