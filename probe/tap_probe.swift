// Probe: can we capture system audio via Core Audio Process Tap on this macOS?
// Prints RMS levels once per 100ms for ~4 seconds, then exits.
import Foundation
import CoreAudio
import AVFoundation

func fourCC(_ s: String) -> OSStatus {
    var v: UInt32 = 0
    for c in s.utf8 { v = (v << 8) | UInt32(c) }
    return OSStatus(bitPattern: v)
}

let tapDescription = CATapDescription(stereoGlobalTapButExcludeProcesses: [])
tapDescription.uuid = UUID()
tapDescription.muteBehavior = .unmuted

var tapID = AudioObjectID(kAudioObjectUnknown)
let status = AudioHardwareCreateProcessTap(tapDescription, &tapID)
FileHandle.standardError.write("createTap status=\(status) tapID=\(tapID)\n".data(using: .utf8)!)
if status != noErr { exit(1) }

// Get the tap's stream format
var addr = AudioObjectPropertyAddress(
    mSelector: kAudioTapPropertyFormat,
    mScope: kAudioObjectPropertyScopeGlobal,
    mElement: kAudioObjectPropertyElementMain)
var asbd = AudioStreamBasicDescription()
var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
let s2 = AudioObjectGetPropertyData(tapID, &addr, 0, nil, &size, &asbd)
FileHandle.standardError.write("format status=\(s2) rate=\(asbd.mSampleRate) ch=\(asbd.mChannelsPerFrame) flags=\(asbd.mFormatFlags) bits=\(asbd.mBitsPerChannel)\n".data(using: .utf8)!)

FileHandle.standardError.write("tap created ok\n".data(using: .utf8)!)
AudioHardwareDestroyProcessTap(tapID)
