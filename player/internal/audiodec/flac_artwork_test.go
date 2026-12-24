package audiodec

import (
	"bytes"
	"slices"
	"testing"
)

// Embedded artwork must not be downloaded before the first sample: originals are
// fetched over the internet, and a large picture block delays playback start.
func TestFLACSkipsArtworkUnread(t *testing.T) {
	if !flacEnabled {
		t.Skip("decoder disabled")
	}
	clean := fixture(t, "clean.flac", 44100, "-sample_fmt", "s16")
	want := decodeAll(t, mustOpen(t, clean, nil))

	// Insert a 4 MiB PICTURE block directly after STREAMINFO.
	const art = 4 << 20
	streamInfoEnd := 4 + 4 + flacStreamInfoSize
	if clean[4]&0x80 != 0 {
		t.Fatal("fixture has STREAMINFO as its only metadata block")
	}
	picture := append([]byte{6, art >> 16 & 0xff, art >> 8 & 0xff, art & 0xff}, make([]byte, art)...)
	file := slices.Concat(clean[:streamInfoEnd], picture, clean[streamInfoEnd:])

	r := &countingReader{Reader: bytes.NewReader(file)}
	d, err := Open(r)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]int32, 3000)
	if _, err := d.Read(buf); err != nil {
		t.Fatal(err)
	}
	if r.read > art/8 {
		t.Fatalf("read %d bytes before the first samples; artwork (%d bytes) must be skipped", r.read, art)
	}
	if got := decodeAll(t, mustOpen(t, file, nil)); !slices.Equal(got, want) {
		t.Fatal("decoded audio differs from the file without artwork")
	}
}
