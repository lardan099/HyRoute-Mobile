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
  var compact: Bool?

  static func readVPNJournal(send: (Data) async throws -> Data) async throws -> Data {
    do {
      return try await readVPNJournal(compact: false, send: send)
    } catch {
      try Task.checkCancellation()
      // Discard a broken transfer. Retry from a fresh snapshot with
      // smaller messages, never combining pages from two snapshots.
      return try await readVPNJournal(compact: true, send: send)
    }
  }

  private static func readVPNJournal(compact: Bool, send: (Data) async throws -> Data) async throws -> Data {
    let token = UUID()
    let encoder = JSONEncoder()
    func fetch(_ offset: Int) async throws -> Data {
      let request = Self(action: .vpnJournal, transfer: token, offset: offset, compact: compact)
      return try await send(encoder.encode(request))
    }
    let first = try await fetch(0)
    return try await TrafficJournalTransfer.read(first: first, pageSize: TrafficJournalTransfer.journalPageSize(compact), next: fetch)
  }
}

struct TrafficJournalTransfer {
  struct InvalidResponse: Error {}

  static let pageSize = 3 * 1024
  static func journalPageSize(_ compact: Bool) -> Int { compact ? 768 : pageSize }
  static let maximumSize = 48 * 1024
  let token: UUID
  private let snapshot: Data

  init?(token: UUID, snapshot: Data, limit: Int = Self.maximumSize) {
    guard (1...limit).contains(snapshot.count) else { return nil }
    self.token = token
    self.snapshot = snapshot
  }

  static func vpnJournalReply(_ command: TrafficCommand, snapshot: inout Self?, load: () -> Data) -> Data? {
    guard let token = command.transfer else { return load() }
    let offset = command.offset ?? 0
    if offset == 0 { snapshot = Self(token: token, snapshot: load()) }
    guard snapshot?.token == token else { return nil }
    let page = snapshot?.page(at: offset, size: journalPageSize(command.compact == true))
    if page?.first == 1 { snapshot = nil }
    return page
  }

  // The leading byte is 0 when more data is available and 1 on the last page.
  func page(at offset: Int, size: Int = Self.pageSize) -> Data? {
    guard size > 0, size <= Self.pageSize, offset >= 0, offset < snapshot.count, offset % size == 0 else { return nil }
    let end = min(offset + size, snapshot.count)
    var reply = Data([end == snapshot.count ? 1 : 0])
    reply.append(snapshot.subdata(in: offset..<end))
    return reply
  }

  static func read(first: Data, maximumSize: Int = Self.maximumSize, pageSize: Int = Self.pageSize,
                   next: (Int) async throws -> Data) async throws -> Data {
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

// Probe snapshots include all servers and may exceed a single provider message.
// Keep both directions in memory, even when no shared container is available.
struct ProbeCommand: Codable {
  enum Action: String, Codable { case start, status, cancel, upload, page }
  let action: Action
  let token: UUID
  var scope: String?
  var id: String?
  var state: String?
  var offset: Int?
  var chunk: Data?
  static let chunkSize = 2048
  static let limit = 8 * 1024 * 1024

  func exchange(send: (Data) async throws -> Data) async throws -> Data {
    let encoder = JSONEncoder()
    encoder.outputFormatting = .withoutEscapingSlashes
    var command = self
    if let state, state.utf8.count > Self.chunkSize {
      let data = Data(state.utf8)
      guard data.count <= Self.limit else { throw TrafficJournalTransfer.InvalidResponse() }
      for start in stride(from: 0, to: data.count, by: Self.chunkSize) {
        try Task.checkCancellation()
        let part = data.subdata(in: start..<min(start + Self.chunkSize, data.count))
        let upload = Self(action: .upload, token: token, offset: start, chunk: part)
        let ack = try await send(encoder.encode(upload))
        guard ack == Data([1]) else { throw TrafficJournalTransfer.InvalidResponse() }
      }
      command.state = nil
      command.offset = data.count
    }
    let first = try await send(encoder.encode(command))
    if first.first == UInt8(ascii: "{") { return first }
    return try await TrafficJournalTransfer.read(first: first, maximumSize: Self.limit) { index in
      try await send(encoder.encode(Self(action: .page, token: token, offset: index)))
    }
  }
}

struct ProbeTransfer {
  private var uploadToken: UUID?
  private var bytes = Data()
  private var response: TrafficJournalTransfer?

  mutating func append(_ command: ProbeCommand) -> Data? {
    guard let part = command.chunk, (1...ProbeCommand.chunkSize).contains(part.count) else { return nil }
    if command.offset == 0 { uploadToken = command.token; bytes = Data() }
    guard uploadToken == command.token, command.offset == bytes.count,
          bytes.count + part.count <= ProbeCommand.limit else { return nil }
    bytes.append(part)
    return Data([1])
  }

  mutating func take(_ command: ProbeCommand) -> String? {
    if let state = command.state { return state }
    guard uploadToken == command.token, command.offset == bytes.count else { return nil }
    defer { bytes = Data(); uploadToken = nil }
    return String(data: bytes, encoding: .utf8)
  }

  mutating func cancel(_ token: UUID) {
    if uploadToken == token { bytes = Data(); uploadToken = nil }
    if response?.token == token { response = nil }
  }

  mutating func reply(_ command: ProbeCommand, snapshot: Data? = nil) -> Data? {
    if let snapshot {
      response = TrafficJournalTransfer(token: command.token, snapshot: snapshot, limit: ProbeCommand.limit)
    }
    guard response?.token == command.token else { return nil }
    let page = response?.page(at: snapshot == nil ? (command.offset ?? -1) : 0)
    if page?.first == 1 { response = nil }
    return page
  }
}
