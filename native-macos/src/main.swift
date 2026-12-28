// TurnRhythm macOS audio tap helper.
//
// Captures every process's audio output through Core Audio Process Tap
// (macOS 14.2+), reduces it to a log-spaced band-energy frame via a real FFT,
// and writes one JSON object per line to stdout. The DSH host plugin reads
// those lines and forwards frames to the browser over SSE.
//
// Protocol: stdout, one JSON object per line, flushed per frame.
//   {"ready":1,"rate":48000,"channels":2,"bands":32}
//   {"t":<unix-ms>,"b":[...0..1],"p":[...0..1],"r":<rms>,"v":<peak>,"s":<1|0>}
// `s` is 1 while audio has been flowing recently, 0 when the tap is idle.
// Errors: {"e":"<code>","d":"<detail>"} then exit(1).

import Foundation
import CoreAudio
import Accelerate

setbuf(stdout, nil)

let bandCount = 32
let fftSize = 2048
let minFrequency: Double = 40
let maxFrequency: Double = 16_000

func emit(_ object: [String: Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: object),
          let line = String(data: data, encoding: .utf8) else { return }
    print(line)
}

func fail(_ code: String, _ detail: String) -> Never {
    emit(["e": code, "d": detail])
    exit(1)
}

// ---------------------------------------------------------------- FFT setup

/// Real-to-complex DFT over `fftSize` samples, producing `fftSize/2` bins.
final class Spectrum {
    private let setup: vDSP_DFT_Setup
    private let window: [Float]
    private let binCount: Int
    /// Frequency (Hz) at the centre of each output band.
    private let bandRanges: [(Int, Int)]
    private let binWidth: Double

    init(sampleRate: Double) {
        binCount = fftSize / 2
        binWidth = sampleRate / Double(fftSize)
        setup = vDSP_DFT_zrop_CreateSetup(nil, vDSP_Length(fftSize), .FORWARD)!

        // Hann window spreads energy across neighbours, which keeps a single
        // tone from lighting up one band and leaving its neighbours dead.
        var hann = [Float](repeating: 0, count: fftSize)
        vDSP_hann_window(&hann, vDSP_Length(fftSize), Int32(vDSP_HANN_NORM))
        window = hann

        var ranges: [(Int, Int)] = []
        let logMin = log10(minFrequency)
        let logMax = log10(maxFrequency)
        for band in 0..<bandCount {
            let lowEdge = pow(10, logMin + (logMax - logMin) * Double(band) / Double(bandCount))
            let highEdge = pow(10, logMin + (logMax - logMin) * Double(band + 1) / Double(bandCount))
            var low = Int((lowEdge / binWidth).rounded(.down))
            var high = Int((highEdge / binWidth).rounded(.up))
            low = max(1, min(binCount - 1, low))
            high = max(low + 1, min(binCount, high))
            ranges.append((low, high))
        }
        bandRanges = ranges
    }

    deinit {
        vDSP_DFT_DestroySetup(setup)
    }

    /// Computes normalised band magnitudes for one window of mono samples.
    func bands(_ samples: [Float]) -> [Float] {
        guard samples.count >= fftSize else { return Array(repeating: 0, count: bandCount) }
        var windowed = [Float](repeating: 0, count: fftSize)
        vDSP_vmul(samples, 1, window, 1, &windowed, 1, vDSP_Length(fftSize))

        // Real input is packed as even/odd samples; the split-complex form
        // expects the interleaved layout vDSP_DFT_zrop uses natively.
        var real = [Float](repeating: 0, count: fftSize / 2)
        var imaginary = [Float](repeating: 0, count: fftSize / 2)
        real.withUnsafeMutableBufferPointer { realBuffer in
            imaginary.withUnsafeMutableBufferPointer { imaginaryBuffer in
                var split = DSPSplitComplex(
                    realp: realBuffer.baseAddress!,
                    imagp: imaginaryBuffer.baseAddress!)
                windowed.withUnsafeBufferPointer { pointer in
                    pointer.baseAddress!.withMemoryRebound(
                        to: DSPComplex.self, capacity: fftSize / 2
                    ) { complex in
                        vDSP_ctoz(complex, 2, &split, 1, vDSP_Length(fftSize / 2))
                    }
                }
            }
        }

        var outputReal = [Float](repeating: 0, count: fftSize / 2)
        var outputImaginary = [Float](repeating: 0, count: fftSize / 2)
        var magnitudes = [Float](repeating: 0, count: binCount)
        real.withUnsafeMutableBufferPointer { realBuffer in
            imaginary.withUnsafeMutableBufferPointer { imaginaryBuffer in
                outputReal.withUnsafeMutableBufferPointer { outReal in
                    outputImaginary.withUnsafeMutableBufferPointer { outImaginary in
                        let input = DSPSplitComplex(
                            realp: realBuffer.baseAddress!,
                            imagp: imaginaryBuffer.baseAddress!)
                        let output = DSPSplitComplex(
                            realp: outReal.baseAddress!,
                            imagp: outImaginary.baseAddress!)
                        vDSP_DFT_Execute(setup, input.realp, input.imagp, output.realp, output.imagp)
                        var result = output
                        magnitudes.withUnsafeMutableBufferPointer { magnitudeBuffer in
                            vDSP_zvabs(&result, 1, magnitudeBuffer.baseAddress!, 1, vDSP_Length(binCount))
                        }
                    }
                }
            }
        }

        // vDSP's DFT is unnormalised; scale so a full-scale sine reads near 1.
        let scale = 2 / Float(fftSize)
        var result = [Float](repeating: 0, count: bandCount)
        for (index, range) in bandRanges.enumerated() {
            var energy: Float = 0
            for bin in range.0..<range.1 {
                let value = magnitudes[bin] * scale
                energy += value * value
            }
            let rms = (energy / Float(range.1 - range.0)).squareRoot()
            // Mild perceptual curve so quiet passages still move the bar.
            result[index] = min(1, max(0, powf(rms * 7.5, 0.58)))
        }
        return result
    }
}

// ------------------------------------------------------------ band envelope

/// One band's running shape. Attack is fast so transients read as rhythm,
/// release is slower so the bar settles instead of flickering.
struct Envelope {
    var value: Float = 0
    var peak: Float = 0
    var peakHold: Int = 0

    mutating func push(_ target: Float) {
        let coefficient: Float = target > value ? 0.55 : 0.12
        value += (target - value) * coefficient
        if value > peak {
            peak = value
            peakHold = 26
        } else if peakHold > 0 {
            peakHold -= 1
        } else {
            peak = max(value, peak * 0.88)
        }
    }
}

// ---------------------------------------------------------------- tap setup

let tapDescription = CATapDescription(stereoGlobalTapButExcludeProcesses: [])
tapDescription.uuid = UUID()
tapDescription.muteBehavior = .unmuted

var tapID = AudioObjectID(kAudioObjectUnknown)
let createStatus = AudioHardwareCreateProcessTap(tapDescription, &tapID)
if createStatus != noErr {
    // -4 is kAudioHardwareIllegalOperationError, usually a denied permission.
    fail("tap_create_failed", "status=\(createStatus)")
}

var uidAddr = AudioObjectPropertyAddress(
    mSelector: kAudioTapPropertyUID,
    mScope: kAudioObjectPropertyScopeGlobal,
    mElement: kAudioObjectPropertyElementMain)
var tapUID: CFString = "" as CFString
var uidSize = UInt32(MemoryLayout<CFString>.size)
withUnsafeMutablePointer(to: &tapUID) { pointer in
    _ = AudioObjectGetPropertyData(tapID, &uidAddr, 0, nil, &uidSize, pointer)
}

var formatAddr = AudioObjectPropertyAddress(
    mSelector: kAudioTapPropertyFormat,
    mScope: kAudioObjectPropertyScopeGlobal,
    mElement: kAudioObjectPropertyElementMain)
var tapFormat = AudioStreamBasicDescription()
var formatSize = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
_ = AudioObjectGetPropertyData(tapID, &formatAddr, 0, nil, &formatSize, &tapFormat)

let sampleRate = tapFormat.mSampleRate > 0 ? tapFormat.mSampleRate : 48_000
let channelCount = max(1, Int(tapFormat.mChannelsPerFrame))
let spectrum = Spectrum(sampleRate: sampleRate)

let aggregateDescription: [String: Any] = [
    kAudioAggregateDeviceNameKey: "TurnRhythmTap",
    kAudioAggregateDeviceUIDKey: UUID().uuidString,
    kAudioAggregateDeviceIsPrivateKey: true,
    kAudioAggregateDeviceIsStackedKey: false,
    kAudioAggregateDeviceTapAutoStartKey: true,
    kAudioAggregateDeviceSubDeviceListKey: [],
    kAudioAggregateDeviceTapListKey: [
        [
            kAudioSubTapDriftCompensationKey: true,
            kAudioSubTapUIDKey: tapUID,
        ],
    ],
]

var aggregateID = AudioObjectID(kAudioObjectUnknown)
let aggregateStatus = AudioHardwareCreateAggregateDevice(
    aggregateDescription as CFDictionary, &aggregateID)
if aggregateStatus != noErr {
    AudioHardwareDestroyProcessTap(tapID)
    fail("aggregate_failed", "status=\(aggregateStatus)")
}

// ---------------------------------------------------------------- analysis

/// Monospaced buffer that always holds the most recent `fftSize` mono samples.
final class SampleBuffer {
    private var storage = [Float](repeating: 0, count: fftSize)
    private var writeIndex = 0
    private let lock = NSLock()

    func append(_ samples: UnsafePointer<Float>, count: Int, stride: Int) {
        lock.lock()
        defer { lock.unlock() }
        var index = 0
        while index < count {
            storage[writeIndex] = samples[index * stride]
            writeIndex = (writeIndex + 1) % fftSize
            index += 1
        }
    }

    /// Returns the buffer in chronological order.
    func snapshot() -> [Float] {
        lock.lock()
        defer { lock.unlock() }
        var ordered = [Float](repeating: 0, count: fftSize)
        let tail = fftSize - writeIndex
        for index in 0..<tail { ordered[index] = storage[writeIndex + index] }
        for index in 0..<writeIndex { ordered[tail + index] = storage[index] }
        return ordered
    }
}

final class Analyser {
    let buffer = SampleBuffer()
    var smoothedRms: Float = 0
    var smoothedPeak: Float = 0
    var lastLoudAt = Date.distantPast
    var envelopes = Array(repeating: Envelope(), count: bandCount)

    func ingest(_ samples: UnsafePointer<Float>, count: Int, stride: Int) {
        buffer.append(samples, count: count, stride: stride)

        var sumSquares: Float = 0
        var peak: Float = 0
        var index = 0
        while index < count {
            let sample = samples[index * stride]
            sumSquares += sample * sample
            if abs(sample) > peak { peak = abs(sample) }
            index += 1
        }
        let rms = count > 0 ? (sumSquares / Float(count)).squareRoot() : 0
        smoothedRms += (rms - smoothedRms) * 0.25
        smoothedPeak += (peak - smoothedPeak) * 0.35
        if rms > 0.003 { lastLoudAt = Date() }
    }

    /// Advances the envelopes to the newest spectrum and returns one frame.
    func frame() -> [String: Any] {
        let levels = spectrum.bands(buffer.snapshot())
        for band in 0..<bandCount {
            envelopes[band].push(levels[band])
        }
        let active = Date().timeIntervalSince(lastLoudAt) < 1.2
        return [
            "t": Int(Date().timeIntervalSince1970 * 1000),
            "b": envelopes.map { Double(round($0.value * 1000) / 1000) },
            "p": envelopes.map { Double(round($0.peak * 1000) / 1000) },
            "r": Double(round(min(1, smoothedRms * 3) * 1000) / 1000),
            "v": Double(round(min(1, smoothedPeak) * 1000) / 1000),
            "s": active ? 1 : 0,
        ]
    }
}

let analyser = Analyser()

var ioProcID: AudioDeviceIOProcID?
let ioProc: AudioDeviceIOProc = { _, _, inInputData, _, _, _, _ in
    let bufferList = inInputData.pointee
    let bufferCount = Int(bufferList.mNumberBuffers)
    withUnsafePointer(to: bufferList.mBuffers) { firstBuffer in
        firstBuffer.withMemoryRebound(to: AudioBuffer.self, capacity: bufferCount) { buffers in
            for index in 0..<bufferCount {
                let buffer = buffers[index]
                guard let data = buffer.mData else { continue }
                let floatCount = Int(buffer.mDataByteSize) / MemoryLayout<Float>.size
                guard floatCount > 0 else { continue }
                let samples = data.assumingMemoryBound(to: Float.self)
                // Interleaved stereo repeats channels per frame; non-interleaved
                // buffers hold one channel each, so stride is 1 there.
                let stride = bufferCount == 1 && channelCount > 1 ? channelCount : 1
                analyser.ingest(samples, count: floatCount / stride, stride: stride)
            }
        }
    }
    return noErr
}

let ioProcStatus = AudioDeviceCreateIOProcID(aggregateID, ioProc, nil, &ioProcID)
if ioProcStatus != noErr {
    AudioHardwareDestroyAggregateDevice(aggregateID)
    AudioHardwareDestroyProcessTap(tapID)
    fail("ioproc_failed", "status=\(ioProcStatus)")
}

let startStatus = AudioDeviceStart(aggregateID, ioProcID)
if startStatus != noErr {
    if let id = ioProcID { AudioDeviceDestroyIOProcID(aggregateID, id) }
    AudioHardwareDestroyAggregateDevice(aggregateID)
    AudioHardwareDestroyProcessTap(tapID)
    fail("start_failed", "status=\(startStatus)")
}

emit([
    "ready": 1,
    "rate": Int(sampleRate),
    "channels": channelCount,
    "bands": bandCount,
])

// --------------------------------------------------------------- main loop

signal(SIGPIPE, SIG_IGN)

let frameInterval: TimeInterval = 1.0 / 30.0
var finish = false
signal(SIGINT) { _ in finish = true }
signal(SIGTERM) { _ in finish = true }

while !finish {
    RunLoop.current.run(until: Date().addingTimeInterval(frameInterval))
    emit(analyser.frame())
}

if let id = ioProcID { AudioDeviceDestroyIOProcID(aggregateID, id) }
AudioHardwareDestroyAggregateDevice(aggregateID)
AudioHardwareDestroyProcessTap(tapID)
