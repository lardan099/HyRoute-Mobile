import Darwin
import Foundation

@main
struct PacketSocketTests {
  static func main() throws {
    var original: [Int32] = [-1, -1]
    precondition(socketpair(AF_UNIX, SOCK_DGRAM, 0, &original) == 0)
    defer { original.forEach { _ = Darwin.close($0) } }

    let packets = (0..<64).map { Data(repeating: UInt8($0), count: 1400) }
    var accepted = 0
    for packet in packets {
      guard PacketSocket.send(packet, family: AF_INET, to: original[0]) == .sent else { break }
      accepted += 1
    }
    precondition(accepted > 0)
    if accepted < packets.count {
      let pending = packets[accepted]
      precondition(PacketSocket.send(pending, family: AF_INET, to: original[0]) == .retry)
      for packet in packets.prefix(accepted) { receive(packet, family: AF_INET, from: original[1]) }
      precondition(PacketSocket.send(pending, family: AF_INET, to: original[0]) == .sent)
      receive(pending, family: AF_INET, from: original[1])
    }

    let pair = try PacketSocket.makePair()
    defer {
      _ = Darwin.close(pair.interface)
      _ = Darwin.close(pair.core)
    }
    for (sender, receiver, family) in [(pair.interface, pair.core, AF_INET), (pair.core, pair.interface, AF_INET6)] {
      for packet in packets {
        precondition(PacketSocket.send(packet, family: family, to: sender) == .sent)
      }
      for packet in packets { receive(packet, family: family, from: receiver) }
    }
    print("Packet socket accepted \(accepted) of \(packets.count) datagrams with default buffers and all \(packets.count) in both directions with configured buffers")
  }

  private static func receive(_ payload: Data, family: Int32, from descriptor: Int32) {
    var buffer = [UInt8](repeating: 0, count: 2048)
    let length = buffer.withUnsafeMutableBytes { Darwin.recv(descriptor, $0.baseAddress, $0.count, MSG_DONTWAIT) }
    precondition(length == payload.count + 4)
    precondition(Array(buffer.prefix(4)) == [0, 0, 0, UInt8(family)])
    precondition(Data(buffer[4..<length]) == payload)
  }
}
