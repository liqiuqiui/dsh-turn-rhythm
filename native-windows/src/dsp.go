package main

// Platform-neutral part of the helper: the wire protocol, the FFT band
// analyser and the WAVEFORMATEX / sample decoders. Nothing here touches
// Windows, so dsp_test.go runs on any host.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sync"
	"time"
)

const (
	bandCount = 32
	fftSize   = 2048
	minFreq   = 40.0
	maxFreq   = 16000.0
)

// ------------------------------------------------------------------ protocol

// readyMessage is the first line printed after the capture stream started.
// Field order matches the documented wire format.
type readyMessage struct {
	Ready    int `json:"ready"`
	Rate     int `json:"rate"`
	Channels int `json:"channels"`
	Bands    int `json:"bands"`
}

// frameMessage is one analysis frame. Slices always hold bandCount values.
type frameMessage struct {
	T int64     `json:"t"`
	B []float64 `json:"b"`
	P []float64 `json:"p"`
	R float64   `json:"r"`
	V float64   `json:"v"`
	S int       `json:"s"`
}

// errorMessage is printed once before exiting with status 1.
type errorMessage struct {
	E string `json:"e"`
	D string `json:"d"`
}

var emitMu sync.Mutex

// emitJSON writes one JSON object followed by a newline as a single write, so
// a concurrent reader never sees a partial line. stdout is unbuffered.
func emitJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	emitMu.Lock()
	defer emitMu.Unlock()
	_, err = os.Stdout.Write(payload)
	return err
}

// ------------------------------------------------------------------- spectrum

// hannNormGain is the scale factor of Apple's vDSP_hann_window(vDSP_HANN_NORM):
// the window is sqrt(8/3) * 0.5 * (1 - cos(2*pi*i/N)), N = fftSize (verified
// against vDSP on macOS: sum == 1672.1854, peak == 1.6329932).
var hannNormGain = math.Sqrt(8.0 / 3.0)

type spectrum struct {
	window     []float64
	bandRanges [][2]int
	binCount   int

	cosTable []float64
	sinTable []float64
	bitRev   []int

	// Scratch buffers reused by every frame.
	real   []float64
	imag   []float64
	mag    []float64
	levels []float64
}

func newSpectrum(sampleRate float64) *spectrum {
	s := &spectrum{binCount: fftSize / 2}
	s.window = make([]float64, fftSize)
	for i := range s.window {
		// Matches vDSP_hann_window(vDSP_HANN_NORM) exactly: the denominator is
		// fftSize (not fftSize-1) and the normalised window carries a
		// sqrt(8/3) gain. Both details change the bar heights visibly.
		s.window[i] = hannNormGain * 0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(fftSize)))
	}

	logMin := math.Log10(minFreq)
	logMax := math.Log10(maxFreq)
	binWidth := sampleRate / float64(fftSize)
	for band := 0; band < bandCount; band++ {
		lowEdge := math.Pow(10, logMin+(logMax-logMin)*float64(band)/float64(bandCount))
		highEdge := math.Pow(10, logMin+(logMax-logMin)*float64(band+1)/float64(bandCount))
		low := int(math.Floor(lowEdge / binWidth))
		high := int(math.Ceil(highEdge / binWidth))
		// Same clamping as the macOS helper.
		if low < 1 {
			low = 1
		}
		if low > s.binCount-1 {
			low = s.binCount - 1
		}
		if high < low+1 {
			high = low + 1
		}
		if high > s.binCount {
			high = s.binCount
		}
		s.bandRanges = append(s.bandRanges, [2]int{low, high})
	}

	s.cosTable = make([]float64, fftSize/2)
	s.sinTable = make([]float64, fftSize/2)
	for i := 0; i < fftSize/2; i++ {
		angle := -2 * math.Pi * float64(i) / float64(fftSize)
		s.cosTable[i] = math.Cos(angle)
		s.sinTable[i] = math.Sin(angle)
	}
	s.bitRev = make([]int, fftSize)
	bits := 0
	for (1 << bits) < fftSize {
		bits++
	}
	for i := 0; i < fftSize; i++ {
		rev := 0
		for b := 0; b < bits; b++ {
			if i&(1<<b) != 0 {
				rev |= 1 << (bits - 1 - b)
			}
		}
		s.bitRev[i] = rev
	}
	s.real = make([]float64, fftSize)
	s.imag = make([]float64, fftSize)
	s.mag = make([]float64, s.binCount)
	s.levels = make([]float64, bandCount)
	return s
}

// fftMagnitudes runs an iterative radix-2 FFT over one fftSize window and
// returns the magnitudes of the first fftSize/2 bins (textbook DFT scale).
func (s *spectrum) fftMagnitudes(samples []float64) []float64 {
	for i := range s.real {
		s.real[i] = 0
		s.imag[i] = 0
	}
	for i := 0; i < fftSize; i++ {
		s.real[s.bitRev[i]] = samples[i] * s.window[i]
	}
	for size := 2; size <= fftSize; size <<= 1 {
		half := size / 2
		step := fftSize / size
		for start := 0; start < fftSize; start += size {
			for k := 0; k < half; k++ {
				wr := s.cosTable[k*step]
				wi := s.sinTable[k*step]
				a := start + k
				b := a + half
				tr := wr*s.real[b] - wi*s.imag[b]
				ti := wr*s.imag[b] + wi*s.real[b]
				s.real[b] = s.real[a] - tr
				s.imag[b] = s.imag[a] - ti
				s.real[a] += tr
				s.imag[a] += ti
			}
		}
	}
	for i := 0; i < s.binCount; i++ {
		s.mag[i] = math.Hypot(s.real[i], s.imag[i])
	}
	return s.mag
}

// bands turns the newest fftSize samples into bandCount levels in 0..1.
// The returned slice is reused on the next call.
func (s *spectrum) bands(samples []float64) []float64 {
	for i := range s.levels {
		s.levels[i] = 0
	}
	if len(samples) < fftSize {
		return s.levels
	}
	mag := s.fftMagnitudes(samples[len(samples)-fftSize:])

	// vDSP's real DFT (vDSP_DFT_zrop) returns twice the magnitude of the
	// textbook DFT; macOS then multiplies by 2/N. Using a textbook DFT here,
	// the same result is obtained with 4/N (calibrated against the Swift
	// helper: a full-scale 1 kHz sine reads 1.0000 at band 17 on both).
	scale := 4.0 / float64(fftSize)
	for band, r := range s.bandRanges {
		energy := 0.0
		for bin := r[0]; bin < r[1] && bin < len(mag); bin++ {
			v := mag[bin] * scale
			energy += v * v
		}
		count := r[1] - r[0]
		if count < 1 {
			count = 1
		}
		rms := math.Sqrt(energy / float64(count))
		level := math.Pow(rms*7.5, 0.58)
		if math.IsNaN(level) || level < 0 {
			level = 0
		}
		if level > 1 {
			level = 1
		}
		s.levels[band] = level
	}
	return s.levels
}

// ------------------------------------------------------------------- envelope

type envelope struct {
	value    float64
	peak     float64
	peakHold int
}

// push advances one band by one output frame. Fast attack (0.55), slow
// release (0.12), peak held for 26 frames then decayed by 0.88 per frame.
func (e *envelope) push(target float64) {
	coefficient := 0.12
	if target > e.value {
		coefficient = 0.55
	}
	e.value += (target - e.value) * coefficient
	if e.value > e.peak {
		e.peak = e.value
		e.peakHold = 26
	} else if e.peakHold > 0 {
		e.peakHold--
	} else {
		e.peak = math.Max(e.value, e.peak*0.88)
	}
}

// ------------------------------------------------------------------- analyser

// idleGap is how long without a packet before the analyser assumes the
// endpoint is idle and feeds itself silence (see frame).
const idleGap = 60 * time.Millisecond

type analyser struct {
	mu sync.Mutex

	sampleRate float64
	spectrum   *spectrum

	ring       []float64 // always the newest fftSize mono samples
	writeIndex int
	snapshot   []float64

	envelopes    []envelope
	smoothedRms  float64
	smoothedPeak float64
	lastLoudAt   time.Time
	lastInputAt  time.Time

	// now is time.Now in production; tests substitute a fake clock.
	now func() time.Time
}

func newAnalyser(sampleRate float64) *analyser {
	return &analyser{
		sampleRate:  sampleRate,
		spectrum:    newSpectrum(sampleRate),
		ring:        make([]float64, fftSize),
		snapshot:    make([]float64, fftSize),
		envelopes:   make([]envelope, bandCount),
		lastInputAt: time.Now(),
		now:         time.Now,
	}
}

// ingest takes one block of mono samples. It is called once per WASAPI
// packet, which mirrors the per-IO-buffer cadence of the macOS helper.
func (a *analyser) ingest(samples []float64) {
	if len(samples) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ingestLocked(samples)
}

func (a *analyser) ingestLocked(samples []float64) {
	now := a.now()
	sumSquares := 0.0
	peak := 0.0
	for _, s := range samples {
		sumSquares += s * s
		if v := math.Abs(s); v > peak {
			peak = v
		}
	}
	rms := math.Sqrt(sumSquares / float64(len(samples)))
	a.smoothedRms += (rms - a.smoothedRms) * 0.25
	a.smoothedPeak += (peak - a.smoothedPeak) * 0.35
	if rms > 0.003 {
		a.lastLoudAt = now
	}
	for _, s := range samples {
		a.ring[a.writeIndex] = s
		a.writeIndex = (a.writeIndex + 1) % len(a.ring)
	}
	a.lastInputAt = now
}

// ingestSilence handles one WASAPI packet whose data is flagged silent.
func (a *analyser) ingestSilence(frames int) {
	if frames <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.silenceLocked(frames)
}

func (a *analyser) silenceLocked(frames int) {
	now := a.now()
	a.smoothedRms += (0 - a.smoothedRms) * 0.25
	a.smoothedPeak += (0 - a.smoothedPeak) * 0.35
	if frames >= len(a.ring) {
		for i := range a.ring {
			a.ring[i] = 0
		}
		a.writeIndex = 0
	} else {
		for i := 0; i < frames; i++ {
			a.ring[a.writeIndex] = 0
			a.writeIndex = (a.writeIndex + 1) % len(a.ring)
		}
	}
	a.lastInputAt = now
}

func (a *analyser) snapshotLocked() []float64 {
	n := len(a.ring)
	tail := n - a.writeIndex
	copy(a.snapshot[:tail], a.ring[a.writeIndex:])
	copy(a.snapshot[tail:], a.ring[:a.writeIndex])
	return a.snapshot
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// frame advances the envelopes by one 30fps step and returns the frame.
func (a *analyser) frame() frameMessage {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	// WASAPI loopback delivers no packets while nothing is rendering, whereas
	// macOS keeps delivering silent IO buffers. Feed the missing silence so
	// the window, RMS and envelopes decay the same way on both platforms.
	if idle := now.Sub(a.lastInputAt); idle > idleGap {
		frames := int(idle.Seconds() * a.sampleRate)
		if frames > fftSize {
			frames = fftSize
		}
		if frames < 1 {
			frames = 1
		}
		a.silenceLocked(frames)
	}

	levels := a.spectrum.bands(a.snapshotLocked())
	for i := range a.envelopes {
		a.envelopes[i].push(levels[i])
	}
	bands := make([]float64, bandCount)
	peaks := make([]float64, bandCount)
	for i := range a.envelopes {
		bands[i] = round3(a.envelopes[i].value)
		peaks[i] = round3(a.envelopes[i].peak)
	}
	active := 0
	if now.Sub(a.lastLoudAt) < 1200*time.Millisecond {
		active = 1
	}
	return frameMessage{
		T: now.UnixMilli(),
		B: bands,
		P: peaks,
		R: round3(math.Min(1, a.smoothedRms*3)),
		V: round3(math.Min(1, a.smoothedPeak)),
		S: active,
	}
}

// --------------------------------------------------------------- mix format

type sampleKind uint8

const (
	sampleFloat32 sampleKind = iota
	sampleInt16
	sampleInt24
	sampleInt32
)

// audioFormat is what the capture loop needs to know about the device mix
// format (WAVEFORMATEX / WAVEFORMATEXTENSIBLE).
type audioFormat struct {
	sampleRate int
	channels   int
	blockAlign int
	bits       int
	kind       sampleKind
}

func (f audioFormat) bytesPerSample() int { return f.bits / 8 }

const (
	waveFormatPCM        = 0x0001
	waveFormatIEEEFloat  = 0x0003
	waveFormatExtensible = 0xFFFE
)

// KSDATAFORMAT_SUBTYPE_* GUIDs in their little-endian in-memory byte order.
var (
	guidSubtypePCM = [16]byte{
		0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x10, 0x00,
		0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71,
	}
	guidSubtypeIEEEFloat = [16]byte{
		0x03, 0x00, 0x00, 0x00, 0x00, 0x00, 0x10, 0x00,
		0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71,
	}
)

// parseMixFormat decodes a WAVEFORMATEX block (and, for WAVE_FORMAT_EXTENSIBLE,
// the SubFormat GUID that follows it). raw must cover 18 bytes, plus 40 for
// the extensible form.
func parseMixFormat(raw []byte) (audioFormat, error) {
	var f audioFormat
	if len(raw) < 18 {
		return f, fmt.Errorf("WAVEFORMATEX too short: %d bytes", len(raw))
	}
	tag := binary.LittleEndian.Uint16(raw[0:2])
	f.channels = int(binary.LittleEndian.Uint16(raw[2:4]))
	f.sampleRate = int(binary.LittleEndian.Uint32(raw[4:8]))
	f.blockAlign = int(binary.LittleEndian.Uint16(raw[12:14]))
	f.bits = int(binary.LittleEndian.Uint16(raw[14:16]))
	cbSize := int(binary.LittleEndian.Uint16(raw[16:18]))

	baseTag := tag
	switch tag {
	case waveFormatPCM, waveFormatIEEEFloat:
	case waveFormatExtensible:
		if cbSize < 22 || len(raw) < 40 {
			return f, fmt.Errorf("WAVEFORMATEXTENSIBLE truncated: cbSize=%d len=%d", cbSize, len(raw))
		}
		sub := raw[24:40]
		switch {
		case bytes.Equal(sub, guidSubtypeIEEEFloat[:]):
			baseTag = waveFormatIEEEFloat
		case bytes.Equal(sub, guidSubtypePCM[:]):
			baseTag = waveFormatPCM
		default:
			return f, fmt.Errorf("unsupported WAVEFORMATEXTENSIBLE SubFormat %x", sub)
		}
	default:
		return f, fmt.Errorf("unsupported WAVEFORMATEX format tag 0x%04x", tag)
	}

	switch baseTag {
	case waveFormatIEEEFloat:
		if f.bits != 32 {
			return f, fmt.Errorf("unsupported IEEE float width: %d bits", f.bits)
		}
		f.kind = sampleFloat32
	case waveFormatPCM:
		switch f.bits {
		case 16:
			f.kind = sampleInt16
		case 24:
			f.kind = sampleInt24
		case 32:
			f.kind = sampleInt32
		default:
			return f, fmt.Errorf("unsupported PCM width: %d bits", f.bits)
		}
	}

	if f.channels < 1 {
		return f, fmt.Errorf("invalid channel count: %d", f.channels)
	}
	if f.sampleRate <= 0 {
		return f, fmt.Errorf("invalid sample rate: %d", f.sampleRate)
	}
	if f.bits%8 != 0 || f.blockAlign < f.channels*f.bytesPerSample() {
		return f, fmt.Errorf("blockAlign %d too small for %d channels x %d bits", f.blockAlign, f.channels, f.bits)
	}
	return f, nil
}

// decodeMono converts the first channel of `frames` interleaved frames in raw
// into dst and returns how many samples were written.
//
// Channel 0 (not a channel average) is what the macOS helper feeds its FFT
// (`samples[index * stride]`), so the two platforms see the same signal.
func decodeMono(dst []float64, raw []byte, frames int, f audioFormat) int {
	if frames > len(dst) {
		frames = len(dst)
	}
	written := 0
	for i := 0; i < frames; i++ {
		off := i * f.blockAlign
		if off+f.bytesPerSample() > len(raw) {
			break
		}
		dst[written] = decodeSample(raw[off:], f.kind)
		written++
	}
	return written
}

func decodeSample(b []byte, kind sampleKind) float64 {
	var v float64
	switch kind {
	case sampleFloat32:
		v = float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
	case sampleInt16:
		v = float64(int16(binary.LittleEndian.Uint16(b))) / 32768
	case sampleInt24:
		u := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
		if u&0x800000 != 0 {
			u |= 0xFF000000
		}
		v = float64(int32(u)) / 8388608
	case sampleInt32:
		v = float64(int32(binary.LittleEndian.Uint32(b))) / 2147483648
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
