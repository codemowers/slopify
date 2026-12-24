; Stereo volume and one biquad per channel. Emulated only, not tried on a DSP.
; Audio enters and leaves where the Beocreate profiles have it: the Raspberry
; Pi through sample rate converter 0, the amplifiers on two serial ports.
; Clocks, converters and routing registers are not set here.

.equ IN_L, 0xfc30
.equ IN_R, 0xfc31
.equ FRAME, 0x10	; position, start, length of the circular history in DM1
.equ VOLUME, 0x18
.equ COEFS, 0x20	; b2 b1 b0 a2 a1, with a1 and a2 added (not subtracted)

.dm0 FRAME, 0, 0, 64
.dm0 VOLUME, 0.5
; 1 kHz Butterworth low-pass at 96 kHz
.dm0 COEFS, 0.00102322, 0.00204644, 0.00102322, -0.91159450, 1.90750163

; Startup sequence common to all the published programs. The meaning of these
; registers is not known.
	sys 0x02
	ld.c r0x00, [0xdcdc]
	st.c r0x00, [0xffd2]
	st.c r0x00, [0xffd0]
	st.c r0x00, [0xf450]
	st.c r0x00, [0xf400]
	li r0x238, 0
	li r0x230, 0
	li r0x23c, 0x10
	li r0x220, 0
	ldp.4 a0.0, [0xdce0]	; clear DM1 words 0-63: memory is random after power-on
	ld.c r0x00, [0xdcdc]
	li r0x283, 64
	li r0x300, 0
	loopr 0x00, cleared
	st.6 r0x00, [a0]+0x01.0
cleared:
	li r0x200, sample	; where each sample starts
	st.c r0x00, [0xffc1]
	li r0x200, 1
	st.c r0x00, [0xf462]
	li r0x200, 0
	st.c r0x00, [0xf462]
	li r0x200, 2
	st.c r0x00, [0xffd1]
	sys 0x03
	st.c r0x00, [0xffd2]

wait:	sys 0x05
	nop
	nop
	br 0x01, wait		; until the next sample
	nop
sample:
	nop
	ldp.4 a15.0, [0xdce0]	; plain pointer for ldi
	ldp.4 a14.0, [FRAME]	; advances one word a sample, so off-1 is the past
	ld.c r0x70, [COEFS]	; n0-n3 = b2 b1 b0 a2
	ld.c r0x48, [0x24]	; n4 = a1

; History offsets: left x 0-2, y 4-6; right x 8-10, y 12-14, oldest first.
	ld.c r0x0e, [IN_L]	; m7
	st.6 r0x03, [a14+0x02].1
	ld.c r0x0e, [IN_R]
	st.6 r0x03, [a14+0x0a].1

	ld.6 r0x08, [a14+0x00].0	; m0-m2 = x[n-2] x[n-1] x[n]
	ld.6 r0x05, [a14+0x04].0	; m4-m5 = y[n-2] y[n-1]
	mac x0=dot3.m0.n0
	mul x1, m4, n3
	mul x2, m5, n4
	add x0, x0, x1
	add x0, x0, x2
	st.5 r0x0c, [a14+0x06].0

	ld.6 r0x08, [a14+0x08].0
	ld.6 r0x05, [a14+0x0c].0
	mac x0=dot3.m0.n0
	mul x1, m4, n3
	mul x2, m5, n4
	add x0, x0, x1
	add x0, x0, x2
	st.5 r0x0c, [a14+0x0e].0

	ld.c r0x40, [VOLUME]	; n0
	ld.6 r0x00, [a14+0x06].0
	mul x0, m0, n0
	ld.6 r0x00, [a14+0x0e].0
	mul x1, m0, n0
	nop
	st.5 r0x0c, [a14+0x10].0
	st.5 r0x0c, [a14+0x11].1	; x1
	nop
	ld.6 r0x00, [a14+0x10].0
	st.c r0x00, [0xfcc0]
	ld.6 r0x00, [a14+0x11].0
	st.c r0x00, [0xfcc1]

	adda a14, 1
	nop
	stp.4 a14.0, [FRAME]
	sys 0x02
	ld.c r0x10, [0xf460]
	br 0xc2, 0		; back to wait
	nop
	nop
