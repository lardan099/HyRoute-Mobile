import Foundation

@main
struct TrafficJournalTransferTests {
  struct Event: Codable, Equatable {
    let id: Int
    let profile: String
    let destination: String
  }

  static func main() async throws {
    let state = String(repeating: #"{"name":"🇸🇪 Испытание / \"тест\""}"#, count: 2500)
    let result = Data(String(repeating: "Результат 35 мс ", count: 3500).utf8)
    var probe = ProbeTransfer()
    let start = ProbeCommand(action: .start, token: UUID(), scope: "subscription", id: "local", state: state)
    let received = try await start.exchange { message in
      precondition(message.count <= 4096)
      let command = try JSONDecoder().decode(ProbeCommand.self, from: message)
      switch command.action {
      case .upload:
        return probe.append(command)!
      case .start:
        precondition(probe.take(command) == state)
        return probe.reply(command, snapshot: result)!
      case .page:
        let chunk = probe.reply(command)!
        precondition(chunk.count <= 4096)
        return chunk
      default: preconditionFailure("Unexpected probe command")
      }
    }
    precondition(received == result)
    let upload = ProbeCommand(action: .upload, token: UUID(), offset: 0, chunk: Data([1, 2]))
    precondition(probe.append(upload) == Data([1]))
    precondition(probe.append(ProbeCommand(action: .upload, token: UUID(), offset: 2, chunk: Data([3]))) == nil)
    probe.cancel(upload.token)
    precondition(probe.take(ProbeCommand(action: .start, token: upload.token, offset: 2)) == nil)
    let events = (1...120).map {
      Event(id: $0, profile: String(repeating: "Франкфурт 🌍 ", count: 9),
            destination: "server-\($0).example.test:443")
    }
    let payload = try JSONEncoder().encode(events)
    precondition(payload.count > 5 * TrafficJournalTransfer.pageSize)
    let token = UUID()
    let transfer = TrafficJournalTransfer(token: token, snapshot: payload)!
    precondition(transfer.token == token)
    precondition(transfer.page(at: -1) == nil && transfer.page(at: 1) == nil)
    precondition(transfer.page(at: TrafficJournalTransfer.maximumSize) == nil)

    let messageLimit = 4096
    precondition(payload.count > messageLimit)
    var requests = 0
    let restored = try await TrafficJournalTransfer.read(first: transfer.page(at: 0)!) { offset in
      requests += 1
      precondition(offset == requests * TrafficJournalTransfer.pageSize)
      let reply = transfer.page(at: offset)!
      precondition(reply.count <= messageLimit)
      return reply
    }
    precondition(restored == payload && requests > 1)
    let decoded = try JSONDecoder().decode([Event].self, from: restored)
    precondition(decoded == events)

    let previousVersion = Data("[]".utf8)
    let legacy = try await TrafficJournalTransfer.read(first: previousVersion) { _ in
      preconditionFailure("Legacy replies must not fetch another page")
    }
    precondition(legacy == previousVersion)

    var vpnSnapshot: TrafficJournalTransfer?
    var loads = 0
    let journal = try await TrafficCommand.readVPNJournal { message in
      let command = try JSONDecoder().decode(TrafficCommand.self, from: message)
      precondition(command.action == .vpnJournal && message.count <= 256)
      let reply = TrafficJournalTransfer.vpnJournalReply(command, snapshot: &vpnSnapshot) {
        loads += 1
        return payload
      }
      precondition(reply != nil && reply!.count <= messageLimit)
      return reply!
    }
    precondition(journal == payload && loads == 1 && vpnSnapshot == nil)
    let updated = Data(payload.reversed())
    var firstToken: UUID?
    let retried = try await TrafficCommand.readVPNJournal { message in
      let command = try JSONDecoder().decode(TrafficCommand.self, from: message)
      precondition(message.count <= 256)
      if firstToken == nil { firstToken = command.transfer }
      if command.transfer == firstToken, command.offset != 0 { throw ProviderReply.Unavailable() }
      let compact = command.compact == true
      precondition(compact == (command.transfer != firstToken))
      let reply = TrafficJournalTransfer.vpnJournalReply(command, snapshot: &vpnSnapshot) {
        compact ? updated : payload
      }!
      precondition(!compact || reply.count <= 769)
      return reply
    }
    precondition(retried == updated && vpnSnapshot == nil)
    var failures = 0
    do {
      _ = try await TrafficCommand.readVPNJournal { _ in
        failures += 1
        throw ProviderReply.Unavailable()
      }
      preconditionFailure("An unavailable journal must report failure")
    } catch is ProviderReply.Unavailable { precondition(failures == 2) }
    let oldProvider = try await TrafficCommand.readVPNJournal { _ in previousVersion }
    precondition(oldProvider == previousVersion)
    let oldApp = TrafficJournalTransfer.vpnJournalReply(TrafficCommand(action: .vpnJournal),
                                                         snapshot: &vpnSnapshot) { payload }
    precondition(oldApp == payload)

    var lateReply: ((Data?) -> Void)?
    do {
      _ = try await ProviderReply.receive(timeout: .milliseconds(20)) { lateReply = $0 }
      preconditionFailure("An unresponsive provider must not hang the journal")
    } catch is ProviderReply.Unavailable {}
    lateReply?(payload)
    let emptyAck = try await ProviderReply.receive { reply in reply(Data()) }
    precondition(emptyAck.isEmpty)
    do {
      _ = try await ProviderReply.receive { reply in reply(nil) }
      preconditionFailure("A missing response is not an acknowledgement")
    } catch is ProviderReply.Unavailable {}

    do {
      _ = try await TrafficJournalTransfer.read(first: transfer.page(at: 0)!) { _ in Data() }
      preconditionFailure("An incomplete snapshot must not be shown")
    } catch is TrafficJournalTransfer.InvalidResponse {}

    print("Traffic journal transfer tests passed")
  }
}
