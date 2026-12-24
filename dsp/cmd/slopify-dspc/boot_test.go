package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codemowers/slopify/dsp/internal/selfboot"
)

func testBoot(t *testing.T) (*image, *selfboot.Image, []byte) {
	t.Helper()
	img := assembleString(t, "\tnop\n\tadd x1, x1, y1\n\t.dm0 0x10, 1, 0, 3\n\t.dm0 0x20, 0\n\t.dm1 0, 5\n")
	set := &selfboot.Image{Blocks: []selfboot.Block{{Addr: 0xf050, Words: []uint32{1, 2}}, {Addr: selfboot.StartPulse, Words: []uint32{2, 0}}}}
	copy(set.Header[:], []byte{0xaa, 0, 0, 16, 0, 2, 0, 0x60})
	data, err := buildBoot(img, set)
	if err != nil {
		t.Fatal(err)
	}
	return img, set, data
}

func TestBootImage(t *testing.T) {
	img, set, data := testBoot(t)
	if len(data) != 256 {
		t.Errorf("%d bytes", len(data))
	}
	// Zeros the source sets are stored, words it does not mention are not.
	want := []byte{0, 0, 0, 0x10, 0, 3, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 0x20, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 5}
	if got := data[16:][:len(want)]; !bytes.Equal(got, want) {
		t.Errorf("blocks % x", got)
	}
	img2, set2, err := parseBoot(data)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(img2.program, img.program) || !slices.Equal(img2.dm[0], img.dm[0]) || set2.Header != set.Header {
		t.Error("parsing changed the contents")
	}
	if v, ok := set2.Register(selfboot.StartPulse); !ok || v != 2 {
		t.Errorf("START_PULSE %d %v", v, ok)
	}
	for i := range 116 { // all bytes before the padding
		bad := slices.Clone(data)
		bad[i] ^= 1
		if img, set, err := parseBoot(bad); err == nil {
			if again, err := buildBoot(img, set); err == nil && bytes.Equal(again, data) {
				t.Errorf("byte %d: damage hidden", i)
			} else {
				t.Errorf("byte %d: damage accepted", i)
			}
		}
	}
	for n := range 100 {
		if _, _, err := parseBoot(data[:n]); err == nil {
			t.Errorf("%d bytes accepted", n)
		}
	}
}

func TestChipLimits(t *testing.T) {
	for src, ok := range map[string]bool{
		"\tnop\n\t.dm0 8191, 1\n":      true,
		"\tnop\n\t.dm0 8192, 1\n":      false,
		"\tld.c r0x00, [0x1fff]\n":     true,
		"\tld.c r0x00, [0x2000]\n":     false,
		"\tst.c r0x00, [0xfcc0]\n":     true,
		"\tldi x0x4f, 0x2000\n\tnop\n": true, // may be a count
	} {
		if err := assembleString(t, src).fits("adau1451"); (err == nil) != ok {
			t.Errorf("%q: %v", src, err)
		}
	}
	m, err := newMachine(assembleString(t, "\tld.6 r0x00, [a1+0x00].0\n\tbr 0xc2, 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	m.words, m.a[1].pos = 8192, 8192
	if err := m.runFrame(); err == nil {
		t.Error("pointer past the ADAU1451's memory accepted")
	}
}

// Every published self-boot image must be rebuilt byte for byte, and must hold
// the program the same profile downloads to RAM. SLOPIFY_DSP_PROFILES is
// a directory tree with SigmaStudio or HiFiBerry XML files.
func TestPublishedBootImages(t *testing.T) {
	dir := os.Getenv("SLOPIFY_DSP_PROFILES")
	if dir == "" {
		t.Skip("SLOPIFY_DSP_PROFILES is not set")
	}
	seen := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || filepath.Ext(path) != ".xml" {
			return err
		}
		raw, err := readFile(path)
		if err != nil || !bytes.Contains(raw, []byte("Page_A0_")) {
			return err
		}
		want, err := bootFromXML(raw)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			return nil
		}
		if seen[string(want)] {
			return nil
		}
		seen[string(want)] = true
		img, set, err := parseBoot(want)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			return nil
		}
		got, err := buildBoot(img, set)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: rebuilt image differs (%v)", path, err)
		}
		if program, _, err := parseXML(raw); err != nil || !bytes.Equal(program, packWords(img.program)) {
			t.Errorf("%s: the image holds another program than the RAM download (%v)", path, err)
		}
		if err := img.fits("adau1451"); err != nil {
			t.Logf("%s: %v", path, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d images", len(seen))
	if len(seen) == 0 {
		t.Error("no images found")
	}
}

func TestImageCommand(t *testing.T) {
	_, set, data := testBoot(t)
	dir := t.TempDir()
	profile, out := filepath.Join(dir, "board.xml"), filepath.Join(dir, "boot.bin")
	doc := profileXML{RootActions: []profileAction{{Instr: "writeXbytes", Addr: "60", Name: "Page_A0_S256_N1_idx0", Data: spaced(data)}}}
	var x bytes.Buffer
	x.WriteString("<ROM>")
	for _, a := range doc.RootActions {
		if err := xml.NewEncoder(&x).EncodeElement(a, xml.StartElement{Name: xml.Name{Local: "action"}}); err != nil {
			t.Fatal(err)
		}
	}
	x.WriteString("</ROM>")
	if err := os.WriteFile(profile, x.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"image", "-o", out, "-profile", profile}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, data) {
		t.Error("image without a program differs from the profile")
	}
	if err := run([]string{"image", "-o", out, "-profile", profile, "../../examples/biquad.s"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	img, set2, err := parseBoot(got)
	if err != nil {
		t.Fatal(err)
	}
	want, err := assembleFile("../../examples/biquad.s")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(img.program, want.program) || set2.Header != set.Header || len(set2.Blocks) != len(set.Blocks) {
		t.Error("the image is not the example with the profile's settings")
	}
}

func spaced(b []byte) string {
	var s strings.Builder
	for _, c := range b {
		s.WriteString(strings.ToUpper(string("0123456789abcdef"[c>>4]) + string("0123456789abcdef"[c&15]) + " "))
	}
	return s.String()
}
