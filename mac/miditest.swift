// Prüft auf einem echten Mac: Ist das MIDI-Gerät sichtbar, und kommen die Signale an?
import CoreMIDI
import Foundation
var client = MIDIClientRef(), port = MIDIPortRef()
var got: [[UInt8]] = []
MIDIClientCreate("Test" as CFString, nil, nil, &client)
MIDIInputPortCreateWithBlock(client, "in" as CFString, &port) { list, _ in
  var p = list.pointee.packet
  for _ in 0..<list.pointee.numPackets {
    let n = Int(p.length)
    let b = withUnsafeBytes(of: p.data) { Array($0.prefix(n)) }
    DispatchQueue.main.async { got.append(b) }
    p = MIDIPacketNext(&p).pointee
  }
}
var found = false
for i in 0..<MIDIGetNumberOfSources() {
  let s = MIDIGetSource(i)
  var n: Unmanaged<CFString>?
  MIDIObjectGetStringProperty(s, kMIDIPropertyDisplayName, &n)
  let name = n.map { $0.takeRetainedValue() as String } ?? "?"
  print("Quelle:", name)
  if name.contains("DJ Fernbedienung") { MIDIPortConnectSource(port, s, nil); found = true }
}
guard found else { print("FEHLER: Gerät nicht gefunden"); exit(1) }
// Serato meldet „linkes Deck läuft“: dafür muss es ein gleichnamiges Ziel geben
var out = MIDIPortRef(), sent = false
MIDIOutputPortCreate(client, "out" as CFString, &out)
for i in 0..<MIDIGetNumberOfDestinations() {
  let d = MIDIGetDestination(i)
  var n: Unmanaged<CFString>?
  MIDIObjectGetStringProperty(d, kMIDIPropertyDisplayName, &n)
  if (n.map { $0.takeRetainedValue() as String } ?? "?").contains("DJ Fernbedienung") {
    var l = MIDIPacketList()
    var p = MIDIPacketListInit(&l)
    p = MIDIPacketListAdd(&l, 1024, p, 0, 3, [0x90, 47, 0])
    p = MIDIPacketListAdd(&l, 1024, p, 1, 6, [0x90, 46, 127, 0x90, 50, 127])
    sent = MIDISend(out, d, &l) == noErr
  }
}
print("Ziel gefunden und gesendet:", sent)
guard sent else { exit(1) }
FileManager.default.createFile(atPath: "/tmp/bereit", contents: nil)
RunLoop.main.run(until: Date().addingTimeInterval(8))
print("Empfangen:", got.count, got.prefix(3), got.suffix(3))
let ok = got.contains([0x90, 46, 127]) && got.contains([0x80, 46, 0]) && got.contains([0xB0, 20, 0]) && got.contains([0xB0, 23, 65]) && got.contains([0xB0, 23, 63]) && got.contains([0x90, 53, 127])
print(ok ? "OK" : "FEHLER: Signale fehlen")
exit(ok ? 0 : 1)
