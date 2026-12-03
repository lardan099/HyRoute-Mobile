import Darwin
import Foundation

enum PacketSocket {
  enum SendResult: Equatable { case sent, retry, failed }

  static func makePair() throws -> (interface: Int32, core: Int32) {
    var descriptors: [Int32] = [-1, -1]
    guard socketpair(AF_UNIX, SOCK_DGRAM, 0, &descriptors) == 0 else {
      throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }
    // Darwin's default receive queue for local datagrams is only 4 KiB.
    // Leave space for bursts on both legs without a growing Swift queue.
    for descriptor in descriptors {
      var capacity: Int32 = 256 * 1024
      _ = setsockopt(descriptor, SOL_SOCKET, SO_RCVBUF, &capacity, socklen_t(MemoryLayout<Int32>.size))
    }
    return (descriptors[0], descriptors[1])
  }

  static func send(_ packet: Data, family: Int32, to descriptor: Int32) -> SendResult {
    var framed = Data([0, 0, 0, UInt8(family)])
    framed.append(packet)
    return framed.withUnsafeBytes { bytes in
      let written = Darwin.send(descriptor, bytes.baseAddress, bytes.count, MSG_DONTWAIT)
      if written == bytes.count { return .sent }
      if written < 0 {
        switch errno {
        case ENOBUFS, EAGAIN, EINTR: return .retry
        default: break
        }
      }
      return .failed
    }
  }
}
