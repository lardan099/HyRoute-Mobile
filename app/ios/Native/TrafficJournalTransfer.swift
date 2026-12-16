import Foundation

enum ProviderReply {
  struct Unavailable: Error {}

  // Late replies and cancellations must not resume a request twice.
  static func receive(timeout: Duration = .seconds(10),
                      send: (@escaping (Data?) -> Void) throws -> Void) async throws -> Data {
    try Task.checkCancellation()
    let (stream, continuation) = AsyncStream<Data>.makeStream(bufferingPolicy: .bufferingOldest(1))
    defer { continuation.finish() }
    try send { response in
      if let response { continuation.yield(response) }
      continuation.finish()
    }
    let timer = Task {
      try await Task.sleep(for: timeout)
      continuation.finish()
    }
    defer { timer.cancel() }
    var iterator = stream.makeAsyncIterator()
    let response = await iterator.next()
    try Task.checkCancellation()
    guard let response else { throw Unavailable() }
    return response
  }
}

struct TrafficCommand: Codable {
  enum Action: String, Codable { case trafficStatus, trafficSet, trafficClear, vpnJournal, trafficChunk }
  let action: Action
  var enabled: Bool?
  var transfer: UUID?
  var offset: Int?

  static func readVPNJournal(send: (Data) async throws -> Data) async throws -> Data {
    let token = UUID()
    let encoder = JSONEncoder()
    func fetch(_ offset: Int) async throws -> Data {
      let request = Self(action: .vpnJournal, transfer: token, offset: offset)
      return try await send(encoder.encode(request))
    }
    let first = try await fetch(0)
    return try await TrafficJournalTransfer.read(first: first, next: fetch)
  }
}

struct TrafficJournalTransfer {
  struct InvalidResponse: Error {}

  static let pageSize = 3 * 1024
  static let maximumSize = 48 * 1024
  let token: UUID
  private let snapshot: Data

  init?(token: UUID, snapshot: Data) {
    guard (1...Self.maximumSize).contains(snapshot.count) else { return nil }
    self.token = token
    self.snapshot = snapshot
  }

  static func vpnJournalReply(_ command: TrafficCommand, snapshot: inout Self?, load: () -> Data) -> Data? {
    guard let token = command.transfer else { return load() }
    let offset = command.offset ?? 0
    if offset == 0 { snapshot = Self(token: token, snapshot: load()) }
    guard snapshot?.token == token else { return nil }
    let page = snapshot?.page(at: offset)
    if page?.first == 1 { snapshot = nil }
    return page
  }

  // The leading byte is 0 when more data is available and 1 on the last page.
  func page(at offset: Int) -> Data? {
    guard offset >= 0, offset < snapshot.count, offset % Self.pageSize == 0 else { return nil }
    let end = min(offset + Self.pageSize, snapshot.count)
    var reply = Data([end == snapshot.count ? 1 : 0])
    reply.append(snapshot.subdata(in: offset..<end))
    return reply
  }

  static func read(first: Data, next: (Int) async throws -> Data) async throws -> Data {
    if first.first == UInt8(ascii: "[") {
      // An already-running extension from the previous version can still send a raw array.
      guard first.count <= maximumSize else { throw InvalidResponse() }
      return first
    }

    var page = first
    var result = Data()
    while true {
      try Task.checkCancellation()
      guard let last = page.first, last == 0 || last == 1,
            (2...(pageSize + 1)).contains(page.count),
            result.count + page.count - 1 <= maximumSize else { throw InvalidResponse() }
      result.append(contentsOf: page.dropFirst())
      if last == 1 { return result }
      guard page.count == pageSize + 1, result.count < maximumSize else { throw InvalidResponse() }
      page = try await next(result.count)
    }
  }
}
