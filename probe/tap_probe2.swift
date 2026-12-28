// Probe 2: actually capture audio via an aggregate device + IOProc and print RMS.
import Foundation
import CoreAudio
import AVFoundation

setbuf(stdout, nil)

let tapDescription = CATapDescription(stereoGlobalTapButExcludeProcesses: [])
tapDescription.uuid = UUID()
tapDescription.muteBehavior = .unmuted

var tapID = AudioObjectID(kAudioObjectUnknown)
var st = AudioHardwareCreateProcessTap(tapDescription, &tapID)
guard st == noErr else { print("createTap failed \(st)"); exit(1) }
print("tapID=\(tapID)")

// Read tap UID
var uidAddr = AudioObjectPropertyAddress(mSelector: kAudioTapPropertyUID,
                                         mScope: kAudioObjectPropertyScopeGlobal,
                                         mElement: kAudioObjectPropertyElementMain)
var uidCF: CFString = "" as CFString
var uidSize = UInt32(MemoryLayout<CFString>.size)
st = withUnsafeMutablePointer(to: &uidCF) { p in
    AudioObjectGetPropertyData(tapID, &uidAddr, 0, nil, &uidSize, p)
}
print("uid status=\(st) uid=\(uidCF)")

// Create aggregate device with the tap
let aggDesc: [String: Any] = [
    kAudioAggregateDeviceNameKey: "TurnRhythmTap",
    kAudioAggregateDeviceUIDKey: UUID().uuidString,
    kAudioAggregateDeviceIsPrivateKey: true,
    kAudioAggregateDeviceIsStackedKey: false,
    kAudioAggregateDeviceTapAutoStartKey: true,
    kAudioAggregateDeviceSubDeviceListKey: [],
    kAudioAggregateDeviceTapListKey: [
        [kAudioSubTapDriftCompensationKey: true,
         kAudioSubTapUIDKey: uidCF]
    ],
]
var aggID = AudioObjectID(kAudioObjectUnknown)
st = AudioHardwareCreateAggregateDevice(aggDesc as CFDictionary, &aggID)
print("aggregate status=\(st) aggID=\(aggID)")
guard st == noErr else { exit(1) }

var fmtAddr = AudioObjectPropertyAddress(mSelector: kAudioTapPropertyFormat,
                                         mScope: kAudioObjectPropertyScopeGlobal,
                                         mElement: kAudioObjectPropertyElementMain)
var asbd = AudioStreamBasicDescription()
var s = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
AudioObjectGetPropertyData(tapID, &fmtAddr, 0, nil, &s, &asbd)
print("tap format rate=\(asbd.mSampleRate) ch=\(asbd.mChannelsPerFrame) bits=\(asbd.mBitsPerChannel) flags=\(asbd.mFormatFlags)")

var maxRms: Float = 0
var callbacks = 0
var ioProcID: AudioDeviceIOProcID?
let proc: AudioDeviceIOProc = { _, _, inData, _, _, _, _ in
    callbacks += 1
    let abl = inData
    let list = UnsafeMutableAudioBufferListPointer(UnsafeMutablePointer(mutating: abl))
    for buf in list {
        guard let mData = buf.mData else { continue }
        let count = Int(buf.mDataByteSize) / MemoryLayout<Float>.size
        if count == 0 { continue }
        let ptr = mData.assumingMemoryBound(to: Float.self)
        var sum: Float = 0
        for i in 0..<count { sum += ptr[i] * ptr[i] }
        let rms = (sum / Float(count)).squareRoot()
        if rms > maxRms { maxRms = rms }
    }
    return noErr
}
st = AudioDeviceCreateIOProcID(aggID, proc, nil, &ioProcID)
print("createIOProc status=\(st)")
st = AudioDeviceStart(aggID, ioProcID)
print("start status=\(st)")

let deadline = Date().addingTimeInterval(4)
while Date() < deadline {
    RunLoop.current.run(until: Date().addingTimeInterval(0.1))
    print(String(format: "callbacks=%d maxRms=%.6f", callbacks, maxRms))
}

if let p = ioProcID { AudioDeviceDestroyIOProcID(aggID, p) }
AudioHardwareDestroyAggregateDevice(aggID)
AudioHardwareDestroyProcessTap(tapID)
print("done maxRms=\(maxRms) callbacks=\(callbacks)")
