//go:build windows

// TurnRhythm Windows audio loopback helper.
//
// Captures the default render device's output through WASAPI loopback,
// reduces it to log-spaced band energies via an FFT, and writes one JSON
// object per line to stdout. The DSH host plugin reads those lines and
// forwards frames to the browser over SSE.
//
// The wire protocol is identical to the macOS helper, so both platforms feed
// the same renderer:
//
//	{"ready":1,"rate":48000,"channels":2,"bands":32}
//	{"t":<unix-ms>,"b":[...],"p":[...],"r":<rms>,"v":<peak>,"s":<1|0>}
//
// Errors: {"e":"<code>","d":"<detail>"} then exit(1).
//
// Everything COM related is raw vtable dispatch: WASAPI interfaces derive
// from IUnknown, not IDispatch, so oleutil.CallMethod cannot reach them.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// ------------------------------------------------------------------ COM GUIDs

// guid is the Windows in-memory GUID layout (matches ole.GUID / C GUID).
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	// CLSID_MMDeviceEnumerator {BCDE0395-E52F-467C-8E3D-C4579291692E}
	clsidMMDeviceEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	// IID_IMMDeviceEnumerator {A95664D2-9614-4F35-A746-DE8DB63617E6}
	iidIMMDeviceEnumerator = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	// IID_IAudioClient {1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}
	iidIAudioClient = guid{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	// IID_IAudioCaptureClient {C8ADBD64-E71E-48A0-A4DE-185C395CD317}
	iidIAudioCaptureClient = guid{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

const (
	clsctxAll = 0x17 // CLSCTX_INPROC_SERVER | INPROC_HANDLER | LOCAL_SERVER | REMOTE_SERVER

	eRender  = 0 // EDataFlow
	eConsole = 0 // ERole

	coinitMultithreaded = 0x0

	audclntShareModeShared     = 0
	audclntStreamFlagsLoopback = 0x00020000

	audclntSBufferEmpty       = 0x08890001 // success code: no packet available
	audclntBufferFlagsSilent  = 0x2        // data in this packet is undefined
	audclntEDeviceInvalidated = 0x88890004
	audclntEUnsupportedFormat = 0x88890008
	audclntEServiceNotRunning = 0x88890010
	eInvalidArg               = 0x80070057
	eAccessDenied             = 0x80070005
	errorNotFound             = 0x80070490
	regdbEClassNotRegistered  = 0x80040154
)

// Vtable slot numbers (0..2 are IUnknown::QueryInterface / AddRef / Release).
// The interfaces are not IDispatch, so these indices are the only way to
// reach the methods.
const (
	vtRelease = 2

	vtEnumeratorGetDefaultAudioEndpoint = 4 // IMMDeviceEnumerator::GetDefaultAudioEndpoint

	vtDeviceActivate = 3 // IMMDevice::Activate

	vtAudioClientInitialize   = 3  // IAudioClient::Initialize
	vtAudioClientGetMixFormat = 8  // IAudioClient::GetMixFormat
	vtAudioClientStart        = 10 // IAudioClient::Start
	vtAudioClientStop         = 11 // IAudioClient::Stop
	vtAudioClientGetService   = 14 // IAudioClient::GetService

	vtCaptureGetBuffer         = 3 // IAudioCaptureClient::GetBuffer
	vtCaptureReleaseBuffer     = 4 // IAudioCaptureClient::ReleaseBuffer
	vtCaptureGetNextPacketSize = 5 // IAudioCaptureClient::GetNextPacketSize
)

var (
	modOle32             = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance = modOle32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = modOle32.NewProc("CoTaskMemFree")
)

// ------------------------------------------------------------------ HRESULTs

type appError struct {
	code   string
	detail string
}

func (e *appError) Error() string { return e.code + ": " + e.detail }

func failf(code, format string, args ...any) *appError {
	return &appError{code: code, detail: fmt.Sprintf(format, args...)}
}

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrIs(hr uintptr, code uint32) bool { return uint32(hr) == code }

// hrText renders an HRESULT with the names worth recognising in the field.
func hrText(hr uintptr) string {
	h := uint32(hr)
	name := ""
	switch h {
	case eAccessDenied:
		name = "E_ACCESSDENIED"
	case eInvalidArg:
		name = "E_INVALIDARG"
	case regdbEClassNotRegistered:
		name = "REGDB_E_CLASSNOTREG"
	case errorNotFound:
		name = "ERROR_NOT_FOUND"
	case audclntSBufferEmpty:
		name = "AUDCLNT_S_BUFFER_EMPTY"
	case audclntEDeviceInvalidated:
		name = "AUDCLNT_E_DEVICE_INVALIDATED"
	case audclntEUnsupportedFormat:
		name = "AUDCLNT_E_UNSUPPORTED_FORMAT"
	case audclntEServiceNotRunning:
		name = "AUDCLNT_E_SERVICE_NOT_RUNNING"
	}
	if name != "" {
		return fmt.Sprintf("0x%08X (%s)", h, name)
	}
	return fmt.Sprintf("0x%08X", h)
}

// ---------------------------------------------------------------- vtable glue

// comCall invokes vtable slot index on the COM interface pointer this.
// It returns the raw HRESULT. Callers pass pointers to Go values as uintptr
// arguments; syscall.SyscallN is annotated //go:uintptrkeepalive, so those
// values stay alive for the duration of the call.
func comCall(this unsafe.Pointer, index uintptr, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(this)
	fn := *(*uintptr)(unsafe.Add(vtbl, index*unsafe.Sizeof(uintptr(0))))
	call := make([]uintptr, 0, len(args)+1)
	call = append(call, uintptr(this))
	call = append(call, args...)
	r1, _, _ := syscall.SyscallN(fn, call...)
	return r1
}

func comRelease(this unsafe.Pointer) {
	if this != nil {
		comCall(this, vtRelease) // IUnknown::Release
	}
}

// ------------------------------------------------------------------- capture

// loopback owns every COM interface of one capture session. close releases
// them in reverse acquisition order (Stop before Release, clients before
// their parent).
type loopback struct {
	enumerator    unsafe.Pointer
	device        unsafe.Pointer
	audioClient   unsafe.Pointer
	captureClient unsafe.Pointer
	format        audioFormat
	started       bool
}

func (l *loopback) close() {
	if l.started && l.audioClient != nil {
		comCall(l.audioClient, vtAudioClientStop)
		l.started = false
	}
	if l.captureClient != nil {
		comRelease(l.captureClient)
		l.captureClient = nil
	}
	if l.audioClient != nil {
		comRelease(l.audioClient)
		l.audioClient = nil
	}
	if l.device != nil {
		comRelease(l.device)
		l.device = nil
	}
	if l.enumerator != nil {
		comRelease(l.enumerator)
		l.enumerator = nil
	}
}

// openLoopback builds the full WASAPI loopback chain:
//
//	CoCreateInstance(CLSID_MMDeviceEnumerator)
//	  -> GetDefaultAudioEndpoint(eRender, eConsole)
//	  -> IMMDevice::Activate(IID_IAudioClient)
//	  -> IAudioClient::GetMixFormat
//	  -> IAudioClient::Initialize(SHARED, LOOPBACK, ..., mixFormat)
//	  -> IAudioClient::GetService(IID_IAudioCaptureClient)
func openLoopback() (*loopback, *appError) {
	l := &loopback{}

	var enumerator unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
		0,
		clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
		uintptr(unsafe.Pointer(&enumerator)),
	)
	if hrFailed(hr) || enumerator == nil {
		return nil, failf("enumerator_failed", "CoCreateInstance(MMDeviceEnumerator): hr=%s", hrText(hr))
	}
	l.enumerator = enumerator

	var device unsafe.Pointer
	hr = comCall(l.enumerator, vtEnumeratorGetDefaultAudioEndpoint,
		eRender, eConsole, uintptr(unsafe.Pointer(&device)))
	if hrFailed(hr) || device == nil {
		l.close()
		return nil, failf("no_default_device", "GetDefaultAudioEndpoint: hr=%s", hrText(hr))
	}
	l.device = device

	var audioClient unsafe.Pointer
	hr = comCall(l.device, vtDeviceActivate,
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		clsctxAll, 0,
		uintptr(unsafe.Pointer(&audioClient)))
	if hrFailed(hr) || audioClient == nil {
		l.close()
		return nil, failf("audioclient_failed", "IMMDevice::Activate(IAudioClient): hr=%s", hrText(hr))
	}
	l.audioClient = audioClient

	// GetMixFormat hands back a CoTaskMemAlloc'd WAVEFORMATEX (usually a
	// WAVEFORMATEXTENSIBLE). It must be freed with CoTaskMemFree.
	var mixFormat unsafe.Pointer
	hr = comCall(l.audioClient, vtAudioClientGetMixFormat, uintptr(unsafe.Pointer(&mixFormat)))
	if hrFailed(hr) || mixFormat == nil {
		l.close()
		return nil, failf("mix_format_failed", "IAudioClient::GetMixFormat: hr=%s", hrText(hr))
	}
	head := unsafe.Slice((*byte)(mixFormat), 18)
	total := 18 + int(binary.LittleEndian.Uint16(head[16:18]))
	if total < 18 {
		total = 18
	}
	format, parseErr := parseMixFormat(unsafe.Slice((*byte)(mixFormat), total))
	if parseErr != nil {
		procCoTaskMemFree.Call(uintptr(mixFormat))
		l.close()
		return nil, failf("unsupported_format", "mix format: %v", parseErr)
	}
	l.format = format

	initErr := initializeClient(l.audioClient, mixFormat)
	procCoTaskMemFree.Call(uintptr(mixFormat))
	if initErr != nil {
		l.close()
		return nil, initErr
	}

	var captureClient unsafe.Pointer
	hr = comCall(l.audioClient, vtAudioClientGetService,
		uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
		uintptr(unsafe.Pointer(&captureClient)))
	if hrFailed(hr) || captureClient == nil {
		l.close()
		return nil, failf("capture_client_failed", "IAudioClient::GetService(IAudioCaptureClient): hr=%s", hrText(hr))
	}
	l.captureClient = captureClient
	return l, nil
}

// initializeClient opens the shared-mode loopback stream. In shared mode the
// buffer duration is only a request; 1s is the value Microsoft's loopback
// sample uses. If the engine rejects it, retry with 0 ("let the engine pick").
func initializeClient(client unsafe.Pointer, format unsafe.Pointer) *appError {
	durations := [...]uintptr{10_000_000, 0} // REFERENCE_TIME, 100ns units
	var last uintptr
	for _, duration := range durations {
		hr := comCall(client, vtAudioClientInitialize,
			audclntShareModeShared,
			audclntStreamFlagsLoopback,
			duration,
			0, // hnsPeriodicity: must be 0 in shared mode
			uintptr(format),
			0) // AudioSessionGuid: none
		if !hrFailed(hr) {
			return nil
		}
		last = hr
		if !hrIs(hr, eInvalidArg) {
			break
		}
	}
	return failf("initialize_failed", "IAudioClient::Initialize(loopback): hr=%s", hrText(last))
}

func (l *loopback) start() *appError {
	hr := comCall(l.audioClient, vtAudioClientStart)
	if hrFailed(hr) {
		return failf("start_failed", "IAudioClient::Start: hr=%s", hrText(hr))
	}
	l.started = true
	return nil
}

// captureError maps the HRESULTs that mean "the endpoint went away" to a
// code the host understands. Such an exit is restartable: the plugin's
// supervisor spawns us again and we pick up the new default device.
func captureError(what string, hr uintptr) *appError {
	if hrIs(hr, audclntEDeviceInvalidated) {
		return failf("device_invalidated", "%s: the default render device changed or was removed (hr=%s)", what, hrText(hr))
	}
	return failf("capture_failed", "%s: hr=%s", what, hrText(hr))
}

// drain reads every packet currently queued. It reports whether at least one
// packet was consumed so the caller knows whether to sleep.
func (l *loopback) drain(a *analyser, scratch *[]float64) (bool, *appError) {
	got := false
	// Bounded so a misbehaving driver cannot pin us in this loop.
	for i := 0; i < 64; i++ {
		var packet uint32
		hr := comCall(l.captureClient, vtCaptureGetNextPacketSize, uintptr(unsafe.Pointer(&packet)))
		if hrFailed(hr) {
			return got, captureError("GetNextPacketSize", hr)
		}
		if packet == 0 {
			return got, nil
		}

		var data *byte
		var frames uint32
		var flags uint32
		hr = comCall(l.captureClient, vtCaptureGetBuffer,
			uintptr(unsafe.Pointer(&data)),
			uintptr(unsafe.Pointer(&frames)),
			uintptr(unsafe.Pointer(&flags)),
			0, // pDevicePosition: optional
			0) // pQCPosition: optional
		if hrIs(hr, audclntSBufferEmpty) {
			// Success code, no data: the device is idle. Not an error.
			return got, nil
		}
		if hrFailed(hr) {
			return got, captureError("GetBuffer", hr)
		}
		if frames > 0 {
			switch {
			case flags&audclntBufferFlagsSilent != 0 || data == nil:
				// The sample data is undefined when SILENT is set; feed
				// zeros so the window and envelopes decay.
				a.ingestSilence(int(frames))
			default:
				if cap(*scratch) < int(frames) {
					*scratch = make([]float64, frames)
				}
				buf := (*scratch)[:frames]
				raw := unsafe.Slice(data, int(frames)*l.format.blockAlign)
				if n := decodeMono(buf, raw, int(frames), l.format); n > 0 {
					a.ingest(buf[:n])
				}
			}
			got = true
		}
		// ReleaseBuffer must be called once per successful GetBuffer, even
		// for silent or zero-length packets.
		comCall(l.captureClient, vtCaptureReleaseBuffer, uintptr(frames))
	}
	return got, nil
}

// captureLoop pumps WASAPI packets and emits a frame every ~1/30s from the
// same goroutine, so every COM call happens on the thread that called
// CoInitializeEx (see main: runtime.LockOSThread).
func captureLoop(lb *loopback, a *analyser, stop <-chan struct{}) *appError {
	scratch := make([]float64, 0, fftSize)
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			if err := emitJSON(a.frame()); err != nil {
				return &appError{code: "stdout_failed", detail: err.Error()}
			}
		default:
		}

		got, err := lb.drain(a, &scratch)
		if err != nil {
			return err
		}
		if !got {
			// Loopback delivers nothing while idle; poll without spinning.
			time.Sleep(4 * time.Millisecond)
		}
	}
}

// ---------------------------------------------------------------------- main

func main() {
	// COM is apartment-per-thread and the capture loop must stay on the
	// thread that called CoInitializeEx; Go otherwise migrates goroutines.
	runtime.LockOSThread()
	if err := run(); err != nil {
		if err.code != "stdout_failed" {
			_ = emitJSON(errorMessage{E: err.code, D: err.detail})
		}
		os.Exit(1)
	}
}

func run() *appError {
	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if hrFailed(hr) && !hrIs(hr, 1 /* S_FALSE: already initialised */) {
		return failf("com_init_failed", "CoInitializeEx(MTA): hr=%s", hrText(hr))
	}
	defer procCoUninitialize.Call()

	lb, err := openLoopback()
	if err != nil {
		return err
	}
	defer lb.close()

	if err := lb.start(); err != nil {
		return err
	}

	a := newAnalyser(float64(lb.format.sampleRate))
	if err := emitJSON(readyMessage{
		Ready:    1,
		Rate:     lb.format.sampleRate,
		Channels: lb.format.channels,
		Bands:    bandCount,
	}); err != nil {
		return &appError{code: "stdout_failed", detail: err.Error()}
	}

	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			close(stop)
		case <-stop:
		}
	}()

	return captureLoop(lb, a, stop)
}
