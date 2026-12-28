package main

// These tests run on any host (macOS, Linux, Windows). They pin the DSP to
// numbers measured from the real macOS helper (native-macos/src/main.swift,
// run on the same machine with the same test signals), so a change that would
// make the two platforms look different fails here.

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

const testRate = 48000.0

func sineSignal(freq, amp float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = amp * math.Sin(2*math.Pi*freq*float64(i)/testRate)
	}
	return out
}

func closeEnough(t *testing.T, got, want []float64, tol float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("length %d, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(got[i]-want[i]) > tol {
			t.Errorf("band %d: got %.6f, want %.4f (tol %g)", i, got[i], want[i], tol)
		}
	}
}

func TestBandRangesMatchMacOS(t *testing.T) {
	s := newSpectrum(testRate)
	want := "1-3,2-3,2-3,2-4,3-5,4-6,5-7,6-8,7-10,9-12,11-14,13-17,16-20,19-24,23-29,28-35," +
		"34-42,41-50,49-60,59-73,72-88,87-105,104-127,126-153,152-185,184-222,221-268," +
		"267-323,322-390,389-470,469-567,566-683"
	parts := make([]string, 0, bandCount)
	for _, r := range s.bandRanges {
		parts = append(parts, itoa(r[0])+"-"+itoa(r[1]))
	}
	if got := strings.Join(parts, ","); got != want {
		t.Fatalf("band ranges differ from macOS:\n got %s\nwant %s", got, want)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// TestHannWindowMatchesVDSP pins the window to vDSP_hann_window(NORM):
// sum == 1672.1854 and peak == 1.6329932 were measured from Accelerate.
func TestHannWindowMatchesVDSP(t *testing.T) {
	s := newSpectrum(testRate)
	sum := 0.0
	for _, w := range s.window {
		sum += w
	}
	if math.Abs(sum-1672.1854) > 0.01 {
		t.Errorf("window sum = %.4f, want 1672.1854", sum)
	}
	if math.Abs(s.window[1024]-1.6329932) > 1e-6 {
		t.Errorf("window[1024] = %.7f, want 1.6329932", s.window[1024])
	}
	if math.Abs(s.window[512]-0.8164966) > 1e-6 {
		t.Errorf("window[512] = %.7f, want 0.8164966", s.window[512])
	}
	if s.window[0] != 0 {
		t.Errorf("window[0] = %v, want 0", s.window[0])
	}
}

// TestBandLevelsMatchMacOS compares the Go spectrum against the Swift helper's
// output for the same synthetic signals (values printed with 4 decimals).
func TestBandLevelsMatchMacOS(t *testing.T) {
	s := newSpectrum(testRate)
	dc := make([]float64, fftSize)
	for i := range dc {
		dc[i] = 0.5
	}
	cases := []struct {
		name string
		data []float64
		want []float64
	}{
		{"full-scale 1kHz", sineSignal(1000, 1.0, fftSize), []float64{
			0.0041, 0.0041, 0.0041, 0.0041, 0.0042, 0.0043, 0.0044, 0.0045,
			0.0047, 0.0051, 0.0056, 0.0064, 0.0077, 0.0100, 0.0154, 0.0340,
			0.5967, 1.0000, 0.0491, 0.0106, 0.0042, 0.0021, 0.0012, 0.0007,
			0.0004, 0.0003, 0.0002, 0.0001, 0.0001, 0.0001, 0.0001, 0.0000,
		}},
		{"half-scale 1kHz", sineSignal(1000, 0.5, fftSize), []float64{
			0.0027, 0.0027, 0.0027, 0.0028, 0.0028, 0.0029, 0.0029, 0.0030,
			0.0031, 0.0034, 0.0037, 0.0043, 0.0051, 0.0067, 0.0103, 0.0227,
			0.3992, 1.0000, 0.0329, 0.0071, 0.0028, 0.0014, 0.0008, 0.0005,
			0.0003, 0.0002, 0.0001, 0.0001, 0.0001, 0.0000, 0.0001, 0.0000,
		}},
		{"full-scale 100Hz", sineSignal(100, 1.0, fftSize), []float64{
			0.4261, 0.5074, 0.5074, 1.0000, 1.0000, 1.0000, 1.0000, 0.7441,
			0.2659, 0.1023, 0.0569, 0.0350, 0.0217, 0.0145, 0.0096, 0.0065,
			0.0045, 0.0032, 0.0023, 0.0016, 0.0011, 0.0008, 0.0006, 0.0004,
			0.0003, 0.0002, 0.0002, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001,
		}},
		{"full-scale 8kHz", sineSignal(8000, 1.0, fftSize), []float64{
			0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001,
			0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001,
			0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0002, 0.0002,
			0.0003, 0.0004, 0.0008, 0.0056, 1.0000, 0.0013, 0.0003, 0.0001,
		}},
		{"dc 0.5", dc, []float64{
			1.0000, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
			0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		}},
	}
	for _, c := range cases {
		got := append([]float64(nil), s.bands(c.data)...)
		closeEnough(t, got, c.want, 5e-4)
	}
}

func TestBandsShortInputIsSilent(t *testing.T) {
	s := newSpectrum(testRate)
	got := s.bands(make([]float64, fftSize-1))
	for i, v := range got {
		if v != 0 {
			t.Fatalf("band %d = %v for a short window, want 0", i, v)
		}
	}
}

func TestEnvelopeAttackReleasePeakHold(t *testing.T) {
	e := envelope{}
	e.push(1)
	if math.Abs(e.value-0.55) > 1e-12 || math.Abs(e.peak-0.55) > 1e-12 || e.peakHold != 26 {
		t.Fatalf("after first push: value=%v peak=%v hold=%d", e.value, e.peak, e.peakHold)
	}
	e.push(1)
	if math.Abs(e.value-0.7975) > 1e-12 {
		t.Fatalf("attack step: value=%v, want 0.7975", e.value)
	}

	// Release coefficient is 0.12 while the peak is held for 26 frames.
	before := e.value
	e.push(0)
	if math.Abs(e.value-before*0.88) > 1e-12 {
		t.Fatalf("release step: value=%v, want %v", e.value, before*0.88)
	}
	if e.peakHold != 25 || math.Abs(e.peak-0.7975) > 1e-12 {
		t.Fatalf("peak should still be held: peak=%v hold=%d", e.peak, e.peakHold)
	}

	// Drain the hold, then one more push decays the peak by 0.88.
	e2 := envelope{}
	e2.push(1) // value 0.55, peak 0.55, hold 26
	for i := 0; i < 26; i++ {
		e2.push(0)
	}
	if e2.peakHold != 0 || math.Abs(e2.peak-0.55) > 1e-12 {
		t.Fatalf("after 26 hold frames: peak=%v hold=%d", e2.peak, e2.peakHold)
	}
	e2.push(0)
	if math.Abs(e2.peak-0.55*0.88) > 1e-12 {
		t.Fatalf("peak decay: %v, want %v", e2.peak, 0.55*0.88)
	}
}

func TestDecodeFloat32ChannelZero(t *testing.T) {
	f := audioFormat{sampleRate: 48000, channels: 2, blockAlign: 8, bits: 32, kind: sampleFloat32}
	raw := make([]byte, 8*3)
	binary.LittleEndian.PutUint32(raw[0:], math.Float32bits(0.5))
	binary.LittleEndian.PutUint32(raw[4:], math.Float32bits(-0.9)) // right channel: ignored
	binary.LittleEndian.PutUint32(raw[8:], math.Float32bits(-0.25))
	binary.LittleEndian.PutUint32(raw[12:], math.Float32bits(0.9))
	binary.LittleEndian.PutUint32(raw[16:], math.Float32bits(1.0))

	dst := make([]float64, 3)
	n := decodeMono(dst, raw, 3, f)
	if n != 3 {
		t.Fatalf("wrote %d samples, want 3", n)
	}
	want := []float64{0.5, -0.25, 1.0}
	for i := range want {
		if math.Abs(dst[i]-want[i]) > 1e-6 {
			t.Errorf("sample %d = %v, want %v (channel 0)", i, dst[i], want[i])
		}
	}
}

func TestDecodeInt16(t *testing.T) {
	f := audioFormat{sampleRate: 48000, channels: 2, blockAlign: 4, bits: 16, kind: sampleInt16}
	raw := make([]byte, 4*3)
	binary.LittleEndian.PutUint16(raw[0:], 16384) // 0.5
	binary.LittleEndian.PutUint16(raw[2:], 32767)
	binary.LittleEndian.PutUint16(raw[4:], uint16(0x8000)) // -32768 -> -1
	binary.LittleEndian.PutUint16(raw[6:], 1)
	binary.LittleEndian.PutUint16(raw[8:], uint16(0xFFFF)) // -1

	dst := make([]float64, 3)
	if n := decodeMono(dst, raw, 3, f); n != 3 {
		t.Fatalf("wrote %d samples, want 3", n)
	}
	if math.Abs(dst[0]-0.5) > 1e-9 {
		t.Errorf("sample 0 = %v, want 0.5", dst[0])
	}
	if math.Abs(dst[1]+1) > 1e-9 {
		t.Errorf("sample 1 = %v, want -1", dst[1])
	}
	if math.Abs(dst[2]-(-1.0/32768.0)) > 1e-9 {
		t.Errorf("sample 2 = %v, want %v", dst[2], -1.0/32768.0)
	}
}

func TestDecodeInt24AndInt32(t *testing.T) {
	f24 := audioFormat{sampleRate: 48000, channels: 1, blockAlign: 3, bits: 24, kind: sampleInt24}
	raw := []byte{0xFF, 0xFF, 0x7F, 0x00, 0x00, 0x80, 0x00, 0x00, 0x40}
	dst := make([]float64, 3)
	if n := decodeMono(dst, raw, 3, f24); n != 3 {
		t.Fatalf("int24: wrote %d, want 3", n)
	}
	if math.Abs(dst[0]-0.99999988) > 1e-6 || math.Abs(dst[1]+1) > 1e-9 || math.Abs(dst[2]-0.5) > 1e-6 {
		t.Errorf("int24 decoded %v", dst)
	}

	f32 := audioFormat{sampleRate: 48000, channels: 1, blockAlign: 4, bits: 32, kind: sampleInt32}
	raw32 := make([]byte, 8)
	binary.LittleEndian.PutUint32(raw32[0:], 0x40000000) // 0.5
	binary.LittleEndian.PutUint32(raw32[4:], 0x80000000) // -1
	dst32 := make([]float64, 2)
	decodeMono(dst32, raw32, 2, f32)
	if math.Abs(dst32[0]-0.5) > 1e-9 || math.Abs(dst32[1]+1) > 1e-9 {
		t.Errorf("int32 decoded %v", dst32)
	}
}

func extensibleFormat(sub [16]byte, bits uint16, blockAlign uint16) []byte {
	raw := make([]byte, 40)
	binary.LittleEndian.PutUint16(raw[0:], waveFormatExtensible)
	binary.LittleEndian.PutUint16(raw[2:], 2)      // channels
	binary.LittleEndian.PutUint32(raw[4:], 48000)  // sample rate
	binary.LittleEndian.PutUint32(raw[8:], 384000) // avg bytes/sec
	binary.LittleEndian.PutUint16(raw[12:], blockAlign)
	binary.LittleEndian.PutUint16(raw[14:], bits)
	binary.LittleEndian.PutUint16(raw[16:], 22) // cbSize
	binary.LittleEndian.PutUint16(raw[18:], bits)
	binary.LittleEndian.PutUint32(raw[20:], 3) // channel mask
	copy(raw[24:40], sub[:])
	return raw
}

func TestParseMixFormatExtensibleFloat(t *testing.T) {
	raw := extensibleFormat(guidSubtypeIEEEFloat, 32, 8)
	f, err := parseMixFormat(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.kind != sampleFloat32 || f.sampleRate != 48000 || f.channels != 2 || f.blockAlign != 8 || f.bits != 32 {
		t.Fatalf("unexpected format: %+v", f)
	}
}

func TestParseMixFormatExtensiblePCM16(t *testing.T) {
	raw := extensibleFormat(guidSubtypePCM, 16, 4)
	f, err := parseMixFormat(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.kind != sampleInt16 || f.bits != 16 || f.blockAlign != 4 {
		t.Fatalf("unexpected format: %+v", f)
	}
}

func TestParseMixFormatPlainPCM16(t *testing.T) {
	raw := make([]byte, 18)
	binary.LittleEndian.PutUint16(raw[0:], waveFormatPCM)
	binary.LittleEndian.PutUint16(raw[2:], 2)
	binary.LittleEndian.PutUint32(raw[4:], 44100)
	binary.LittleEndian.PutUint16(raw[12:], 4)
	binary.LittleEndian.PutUint16(raw[14:], 16)
	f, err := parseMixFormat(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.kind != sampleInt16 || f.sampleRate != 44100 || f.channels != 2 {
		t.Fatalf("unexpected format: %+v", f)
	}
}

func TestParseMixFormatRejectsUnknown(t *testing.T) {
	raw := make([]byte, 18)
	binary.LittleEndian.PutUint16(raw[0:], 0x0092) // some ADPCM tag
	if _, err := parseMixFormat(raw); err == nil {
		t.Fatal("expected an error for an unsupported format tag")
	}

	bad := extensibleFormat([16]byte{9, 9, 9, 9}, 32, 8)
	if _, err := parseMixFormat(bad); err == nil {
		t.Fatal("expected an error for an unknown WAVEFORMATEXTENSIBLE SubFormat")
	}

	if _, err := parseMixFormat(make([]byte, 10)); err == nil {
		t.Fatal("expected an error for a truncated WAVEFORMATEX")
	}
}

func TestFrameJSONShape(t *testing.T) {
	a := newAnalyser(testRate)
	f := a.frame()
	if len(f.B) != bandCount || len(f.P) != bandCount {
		t.Fatalf("frame has %d bands / %d peaks, want %d", len(f.B), len(f.P), bandCount)
	}
	if f.S != 0 || f.R != 0 || f.V != 0 {
		t.Fatalf("idle frame not silent: %+v", f)
	}
	payload, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	line := string(payload)
	if !strings.HasPrefix(line, `{"t":`) {
		t.Fatalf("frame must start with t: %s", line)
	}
	// Documented field order t,b,p,r,v,s.
	order := []string{`"t":`, `"b":`, `"p":`, `"r":`, `"v":`, `"s":`}
	last := -1
	for _, key := range order {
		i := strings.Index(line, key)
		if i < 0 || i < last {
			t.Fatalf("field %s missing or out of order in %s", key, line)
		}
		last = i
	}
	var back frameMessage
	if err := json.Unmarshal(payload, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back.B) != bandCount || back.T != f.T {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}

func TestReadyAndErrorJSON(t *testing.T) {
	ready, _ := json.Marshal(readyMessage{Ready: 1, Rate: 48000, Channels: 2, Bands: 32})
	if got, want := string(ready), `{"ready":1,"rate":48000,"channels":2,"bands":32}`; got != want {
		t.Errorf("ready line = %s, want %s", got, want)
	}
	msg, _ := json.Marshal(errorMessage{E: "no_default_device", D: "hr=0x80070490"})
	if got, want := string(msg), `{"e":"no_default_device","d":"hr=0x80070490"}`; got != want {
		t.Errorf("error line = %s, want %s", got, want)
	}
}

func TestSnapshotIsChronological(t *testing.T) {
	a := newAnalyser(testRate)
	for i := range a.ring {
		a.ring[i] = float64(i)
	}
	a.writeIndex = 500
	snap := a.snapshotLocked()
	if snap[0] != 500 || snap[fftSize-1] != 499 {
		t.Fatalf("snapshot order wrong: first=%v last=%v", snap[0], snap[fftSize-1])
	}
}

// TestAnalyserSilenceDecaysAndActiveFlag drives the analyser with a fake clock:
// a tone lights band 17 and sets s=1; with no further packets the idle fill
// decays the bars and flips s to 0 after 1.2s.
func TestAnalyserSilenceDecaysAndActiveFlag(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	a := newAnalyser(testRate)
	a.now = func() time.Time { return clock }

	var f frameMessage
	sampleIndex := 0
	for frame := 0; frame < 30; frame++ {
		for k := 0; k < 3; k++ { // ~33ms of audio per 30fps frame
			buf := make([]float64, 480) // 10ms at 48kHz
			for i := range buf {
				buf[i] = 0.5 * math.Sin(2*math.Pi*1000*float64(sampleIndex)/testRate)
				sampleIndex++
			}
			a.ingest(buf)
			clock = clock.Add(10 * time.Millisecond)
		}
		f = a.frame()
	}
	if f.S != 1 {
		t.Fatalf("s = %d after a tone, want 1", f.S)
	}
	if f.B[17] < 0.9 {
		t.Fatalf("1 kHz tone did not light band 17: %v", f.B[17])
	}
	if f.R <= 0 || f.V <= 0 {
		t.Fatalf("r/v should be non-zero after a tone: r=%v v=%v", f.R, f.V)
	}

	// 1.0s later the 1.2s activity window is still open.
	clock = clock.Add(time.Second)
	if f := a.frame(); f.S != 1 {
		t.Fatalf("s = %d at +1.0s, want 1", f.S)
	}
	// 1.3s after the last loud block: s must be 0.
	clock = clock.Add(300 * time.Millisecond)
	if f := a.frame(); f.S != 0 {
		t.Fatalf("s = %d at +1.3s, want 0", f.S)
	}

	for i := 0; i < 120; i++ {
		clock = clock.Add(time.Second / 30)
		a.frame()
	}
	last := a.frame()
	for i, v := range last.B {
		if v != 0 {
			t.Fatalf("band %d still %v after 4s of silence", i, v)
		}
	}
	if last.R != 0 || last.V != 0 {
		t.Fatalf("r/v did not decay to zero: r=%v v=%v", last.R, last.V)
	}
}

func TestAnalyserPeakHoldIsPerFrame(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	a := newAnalyser(testRate)
	a.now = func() time.Time { return clock }
	// One frame of full-scale DC-ish signal is enough to raise band 0.
	buf := make([]float64, fftSize)
	for i := range buf {
		buf[i] = 0.5
	}
	a.ingest(buf)
	clock = clock.Add(time.Millisecond)
	first := a.frame()
	if first.B[0] == 0 || first.P[0] < first.B[0] {
		t.Fatalf("expected band 0 to rise and peak >= value: %v / %v", first.B[0], first.P[0])
	}
	// Immediately feeding more of the same keeps the peak at least as high.
	clock = clock.Add(time.Second / 30)
	second := a.frame()
	if second.P[0] < first.P[0] {
		t.Fatalf("peak fell while still held: %v -> %v", first.P[0], second.P[0])
	}
}
