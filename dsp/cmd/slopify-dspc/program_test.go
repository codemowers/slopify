package main

import (
	"bytes"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
)

func roundTrip(t *testing.T, words []uint32) string {
	t.Helper()
	var src bytes.Buffer
	if _, err := disassemble(&src, words, nil); err != nil {
		t.Fatal(err)
	}
	text := src.String()
	got, err := assemble(strings.NewReader(text))
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if !slices.Equal(got, words) {
		t.Fatalf("got %08x\nwant %08x\n%s", got, words, text)
	}
	return text
}

func TestKnownEncodings(t *testing.T) {
	for text, words := range map[string][]uint32{
		"nop":                            {0},
		"sys 0x02":                       {2},
		"add x1, x1, y1":                 {0x00840119},
		"else ld.a r0x21, [0xdc30]":      {0x2a21dc30},
		"if ld.a r0x21, [0xdc30]":        {0x3a21dc30},
		"ld.c r0x00, [0x00cd]":           {0x0c0000cd},
		"st.c r0x00, [0xfcc0]":           {0x0d00fcc0},
		"st.6 r0x00, [a14+0x05].0":       {0x0640105e},
		"st.6 r0x00, [a0]+0x01.0":        {0x06405010},
		"ld.6 r0x18, [a1:m4:0x03].0":     {0x06184031},
		"ldp.4 a14.0, [0x0010]":          {0x089c0010},
		"stp.4 a14.0, [0x0010]":          {0x099c0010},
		"li r0x25c, 0x01000000":          {0xc00025c0, 0x81000000},
		"li r0x2cb, 0xffffffff":          {0xc0002cbf, 0x8fffffff},
		"else li r0x293, 0x00000001":     {0xc0002930, 0xa0000001},
		"ldi x0x1f, 0x0025":              {0xc0000000, 0x821f0025},
		"mul x1, x0, m0":                 {0x00044500},
		"mul x0, n0, m0":                 {0x00040080},
		"cmp x1, x0":                     {0x00881010},
		"mov.ge x1, one":                 {0x00200438},
		"ldx i1, [a0:m0:0x80].1":         {0x04188800},
		"stl.5 r0x0c, [a14+0x173].1":     {0xc0000010, 0x80cc973e},
		"stl.5 r0x0c, [a14+0x4d99].0":    {0xc0000012, 0x86cc199e},
		"ldl.6 r0x10, [a14+0x4ad5].1":    {0xc000001a, 0x85109d5e},
		"move a0, a14":                   {0x0000c00e},
		"move a0.base, a14.base":         {0x0000c81e},
		"move a0.len, a14.len":           {0x0000d02e},
		"else test.le":                   {0x20000022},
		"move i0, x0.i":                  {0x0000d840},
		"adda a14, 0x01":                 {0x00002e01},
		"copy y6, y7>>14":                {0x00f4ae0f},
		"adda a1, -1":                    {0x000021ff},
		"mov.4 [0xfd84], dm1[a7]+4":      {0xc0000d91, 0x8047fd84},
		"mov.4 dm0[a6]+4, dm1[0xfda0]":   {0xc0000b91, 0x8046fda0},
		"mov.1 [0xfd94], dm0[a6]+0":      {0xc0000c01, 0x8006fd94},
		"mac y7=dot2.m0.n0, dm0[a1]+-15": {0xe000003d, 0x80000131},
		"mac x2:y2=dot2.m0:m4.n0":        {0xe000000b, 0x88000000},
		"mov.1 [0xfd80], [0x0016]":       {0xc000080f, 0x8d800016},
		"mac x1=dot2.m2.n4, x0+=y0, n0:3=dm0[a1]+5, m4:4=dm1[a0+0]": {0xfd74a205, 0x81800125},
		"mac y0=wide2.m0.n2, x0+=y0, n4:2=dm0[a6]+5, dm1[a0]+4":     {0xe02ca223, 0x804209c5},
	} {
		in := decode(words)
		if in.text != text || in.size != len(words) {
			t.Errorf("decode(%08x) = %q size %d, want %q", words, in.text, in.size, text)
		}
		roundTrip(t, words)
	}
}

func TestLoopAndLabels(t *testing.T) {
	// One seven-pass loop and a backward branch.
	text := roundTrip(t, []uint32{0x03070003, 0x00840119, 0, 0x02010000})
	for _, want := range []string{"loop 7, L0003", "L0003:", "br 0x01, L0000"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	// Targets inside a 64-bit instruction or outside the program stay numeric.
	roundTrip(t, []uint32{0x02010002, 0xc00025c0, 0x81000000, 0x0201ffff})
	// Inserting code moves the loop end.
	words, err := assemble(strings.NewReader("loop 2, end\nnop\nli r0x25c, 1\nend: nop"))
	if err != nil || words[0] != 0x03020004 {
		t.Fatalf("%08x %v", words, err)
	}
}

func TestAssembleErrors(t *testing.T) {
	for _, src := range []string{
		"bogus", "nop 1", "br 0x01, missing", "a: a: nop", "loop 256, 0",
		"ld.6 r0x40, [a1+0x00].0", "ld.6 r0x00, [a16+0x00].0", "ld.6 r0x00, [a1+0x00].2",
		"ld.6 r0x00, [a1", "ld.a r0x100, [0]", "ld.a 1, 2", "li r0x100, 0", "ldp.8 a0.0, [0]", "ldp.4 a0, [0]",
		".word 0x100000000", "if .word 0", "alu", "op64 0x0",
	} {
		if words, err := assemble(strings.NewReader(src)); err == nil {
			t.Errorf("%q assembled to %08x", src, words)
		}
	}
}

func TestRandomWords(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		words := make([]uint32, 300)
		for i := range words {
			words[i] = r.Uint32()
			if i%2 == 0 { // also exercise the memory/immediate long forms
				words[i] = 0xc0000000 | words[i]&0xffff
			}
		}
		roundTrip(t, words)
	}
}

func FuzzAssemble(f *testing.F) {
	f.Add("x: loop 8, x ; c\n\tld.6 r0x00, [a14+0x05].0")
	f.Fuzz(func(t *testing.T, src string) {
		if words, err := assemble(strings.NewReader(src)); err == nil && len(words) > 0 {
			roundTrip(t, words)
		}
	})
}

func TestParseXMLUsesLastDownload(t *testing.T) {
	program, names, err := parseXML([]byte(`<ROM><beometa><metadata type="muteRegister">10</metadata></beometa><page>
<action instr="writeXbytes" addr="49152" ParamName="Program Data">00 00 00 01</action>
<action instr="writeXbytes" addr="62464" ParamName="IC 1.HIBERNATE Register">00 01</action>
<action instr="writeXbytes" addr="49152" ParamName="Program Data">0C 00 00 0A</action></page></ROM>`))
	if err != nil || !bytes.Equal(program, []byte{12, 0, 0, 10}) || names[10] != "muteRegister" || names[62464] != "HIBERNATE" {
		t.Fatal(program, names, err)
	}
}

// SLOPIFY_DSP_CORPUS names a directory of .xml profiles or .prog.bin
// images. The published programs are not redistributed here.
func TestCorpus(t *testing.T) {
	dir := os.Getenv("SLOPIFY_DSP_CORPUS")
	if dir == "" {
		t.Skip("SLOPIFY_DSP_CORPUS is not set")
	}
	if err := verify(io.Discard, []string{dir}); err != nil {
		t.Fatal(err)
	}
}
