import Darwin
import Foundation
import Network
import NetworkExtension

final class PacketTunnelProvider: NEPacketTunnelProvider {
  private struct StartRequest {
    let state: String
    let trafficLogging: Bool
    let generation: Int
    let completion: (Error?) -> Void
  }

  private let worker = DispatchQueue(label: "io.hyroute.tunnel")
  private let journalQueue = DispatchQueue(label: "io.hyroute.tunnel.journal")
  private var packetBridge: PacketBridge?
  private var session: NSObject?
  private var prepared: NSObject?
  private var trafficLogging = false
  private var trafficSnapshot: TrafficJournalTransfer?
  private var vpnJournalSnapshot: TrafficJournalTransfer?
  private var networkMonitor: NWPathMonitor?
  private var memoryWarning: DispatchSourceMemoryPressure?
  private var chainRecovery = ChainRecoveryPolicy()
  private var probe: NSObject?
  private var probeToken: UUID?
  private var probeTransfer = ProbeTransfer()
  private var generation = 0
  private var pendingGeodata: (token: UUID, request: StartRequest)?
  private let journalPath = VPNStorage.providerJournal()
  private lazy var geodataReceiver: GeodataReceiver? = {
    FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first.map {
      GeodataReceiver(directory: $0.appendingPathComponent("hyroute-tunnel-geo", isDirectory: true))
    }
  }()

  override func startTunnel(options: [String: NSObject]?, completionHandler: @escaping (Error?) -> Void) {
    worker.async {
      self.cancelGeodataStart(.cancelled)
      self.generation += 1
      let manualState = options?["state"] as? String
      if manualState != nil, let hints = options?["probeHints"] as? String {
        HyRouteImportProbeHints(hints)
      }
      let journal = self.journalPath
      HyRouteRecordVPNEvent(journal, "vpn_provider_start")
      self.memoryWarning?.cancel()
      let pressure = DispatchSource.makeMemoryPressureSource(eventMask: [.warning, .critical], queue: self.worker)
      pressure.setEventHandler { HyRouteRecordVPNEvent(journal, "vpn_memory_pressure") }
      self.memoryWarning = pressure
      pressure.resume()
      let recoveryEnabled = (self.protocolConfiguration as? NETunnelProviderProtocol)?
        .providerConfiguration?["recovery"] as? Bool == true
      let snapshot = manualState ?? (recoveryEnabled ? VPNStorage.recoveryState() : nil)
      guard let state = snapshot, !state.isEmpty else {
        HyRouteRecordVPNEvent(journal, TunnelStartError.missingOptions.journalEvent)
        completionHandler(TunnelStartError.missingOptions)
        return
      }
      let request = StartRequest(state: state, trafficLogging: options?["trafficLogging"] as? Bool == true,
                                 generation: self.generation, completion: completionHandler)
      if manualState == nil {
        HyRouteRecordVPNEvent(journal, "vpn_system_restart")
        let shared = VPNStorage.sharedGeodata
        self.openTunnel(request, geodata: shared ?? Self.emptyGeodataDirectory,
                        sharedGeodataAvailable: shared.map { FileManager.default.isReadableFile(atPath: $0.path) } ?? false)
      } else if let data = options?["geoSnapshot"] as? Data, data.count <= GeodataTransfer.inlineLimit {
        self.openWithGeodata(request) { HyRouteInstallVPNGeodataSnapshot(data, $0.path) }
      } else if let tokenText = options?["geoTransferToken"] as? String, let token = UUID(uuidString: tokenText) {
        self.pendingGeodata = (token, request)
        self.worker.asyncAfter(deadline: .now() + GeodataTransfer.startupTimeout) { [weak self] in
          guard let self, self.pendingGeodata?.token == token else { return }
          self.cancelGeodataStart(.geodataTransfer)
        }
      } else if HyRouteVPNGeodataKinds(state).isEmpty {
        self.openTunnel(request, geodata: Self.emptyGeodataDirectory)
      } else {
        self.failGeodataStart(request)
      }
    }
  }

  private static var emptyGeodataDirectory: URL {
    FileManager.default.temporaryDirectory.appendingPathComponent("hyroute-geo-unavailable", isDirectory: true)
  }

  private func openWithGeodata(_ request: StartRequest, install: (URL) -> Bool) {
    let directory = FileManager.default.temporaryDirectory
      .appendingPathComponent("hyroute-vpn-geo-\(UUID().uuidString)", isDirectory: true)
    let files = FileManager.default
    defer { try? files.removeItem(at: directory) }
    do {
      try files.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
      guard install(directory) else {
        failGeodataStart(request)
        return
      }
      openTunnel(request, geodata: directory)
    } catch {
      failGeodataStart(request)
    }
  }

  private func failGeodataStart(_ request: StartRequest) {
    let error = TunnelStartError.geodataTransfer
    HyRouteRecordVPNEvent(journalPath, error.journalEvent)
    request.completion(error)
  }

  private func cancelGeodataStart(_ error: TunnelStartError) {
    guard let pending = pendingGeodata else { return }
    pendingGeodata = nil
    geodataReceiver?.abort()
    HyRouteRecordVPNEvent(journalPath, error.journalEvent)
    pending.request.completion(error)
  }

  private func openTunnel(_ request: StartRequest, geodata: URL, sharedGeodataAvailable: Bool = true) {
    let journal = journalPath
    var issue: NSString?
    guard let plan = HyRoutePlanVPN(request.state, geodata.path, &issue) else {
      let failure = TunnelStartError.planFailure(issue as String?, sharedGeodataAvailable: sharedGeodataAvailable)
      HyRouteRecordVPNEvent(journal, failure.journalEvent)
      request.completion(failure)
      return
    }
    guard let prepared = HyRoutePrepareVPN(plan) else {
      HyRouteRecordVPNEvent(journal, TunnelStartError.preparation.journalEvent)
      request.completion(TunnelStartError.preparation)
      return
    }

    HyRouteRecordVPNEvent(journal, "vpn_interface")
    self.setTunnelNetworkSettings(Self.networkSettings()) { error in
      self.worker.async {
        guard request.generation == self.generation else {
          request.completion(TunnelStartError.cancelled)
          return
        }
        do {
          if let error { throw error }
          let bridge = try PacketBridge(flow: self.packetFlow, queue: self.worker)
          guard let session = HyRouteStartVPN(prepared, bridge.coreFD) else {
            bridge.close()
            throw TunnelStartError.engine
          }
          self.packetBridge = bridge
          self.session = session
          self.prepared = prepared
          self.trafficSnapshot = nil
          self.trafficLogging = request.trafficLogging
          HyRouteSetTrafficLogging(session, self.trafficLogging)
          bridge.start()
          HyRouteRecordVPNEvent(journal, "vpn_running")
          request.completion(nil)
          if HyRouteVPNHasChains(prepared) {
            let monitor = NWPathMonitor()
            monitor.start(queue: self.worker)
            self.networkMonitor = monitor
            self.scheduleChainCheck(after: 12)
          }
        } catch {
          let startError = error as? TunnelStartError ?? .networkSettings
          let detail = error as NSError
          let source = detail.domain == TunnelStartError.errorDomain ? "PacketTunnel" : detail.domain
          HyRouteRecordVPNError(journal, startError.journalEvent, source, Int32(clamping: detail.code))
          request.completion(startError)
        }
      }
    }
  }

  private func scheduleChainCheck(after delay: TimeInterval) {
    let expectedGeneration = generation
    worker.asyncAfter(deadline: .now() + delay) { [weak self] in
      guard let self, self.generation == expectedGeneration, let monitor = self.networkMonitor else { return }
      if monitor.currentPath.status == .unsatisfied {
        self.scheduleChainCheck(after: 12)
      } else if let session = self.session {
        DispatchQueue.global(qos: .utility).async {
          let result = HyRouteCheckVPNChains(session)
          self.worker.async {
            guard self.generation == expectedGeneration, self.session === session else { return }
            self.handleChainHealth(result)
          }
        }
      } else {
        self.restartChainEngine()
      }
    }
  }

  private func handleChainHealth(_ result: String) {
    if result == "restart", chainRecovery.canRestart(networkAvailable: networkMonitor?.currentPath.status != .unsatisfied) {
      restartChainEngine()
      return
    }
    if result == "healthy" || result == "idle", reasserting {
      reasserting = false
      chainRecovery = ChainRecoveryPolicy()
      if result == "healthy" { HyRouteRecordVPNEvent(journalPath, "vpn_chain_recovered") }
    }
    scheduleChainCheck(after: result == "failed" || result == "restart" || reasserting ? 5 : 12)
  }

  private func restartChainEngine() {
    guard let prepared, let packetBridge else { return }
    if !chainRecovery.canRestart(networkAvailable: networkMonitor?.currentPath.status != .unsatisfied) {
      scheduleChainCheck(after: 5)
      return
    }
    reasserting = true
    let cooldown = chainRecovery.didRestart()
    HyRouteRecordVPNEvent(journalPath, "vpn_chain_restart")
    cancelProbe()
    if let session { HyRouteStopVPN(session) }
    session = nil
    trafficSnapshot = nil
    // Xray duplicates this descriptor. Keep the Network Extension link and routes
    // installed while the new core creates fresh transport sessions.
    if let restarted = HyRouteStartVPN(prepared, packetBridge.coreFD) {
      HyRouteSetTrafficLogging(restarted, trafficLogging)
      session = restarted
      scheduleChainCheck(after: 2)
    } else {
      HyRouteRecordVPNEvent(journalPath, "vpn_chain_restart_failed")
      scheduleChainCheck(after: TimeInterval(cooldown))
    }
  }

  private func cancelProbe() {
    probeTransfer = ProbeTransfer()
    if let probe { HyRouteCancelProbe(probe) }
    probe = nil
    probeToken = nil
  }

  override func stopTunnel(with reason: NEProviderStopReason, completionHandler: @escaping () -> Void) {
    worker.async {
      HyRouteRecordVPNError(self.journalPath, "vpn_provider_stop", "NEProviderStopReason", Int32(clamping: reason.rawValue))
      self.generation += 1
      self.cancelGeodataStart(.cancelled)
      self.networkMonitor?.cancel()
      self.networkMonitor = nil
      self.memoryWarning?.cancel()
      self.memoryWarning = nil
      self.cancelProbe()
      if let session = self.session { HyRouteStopVPN(session) }
      self.session = nil
      self.trafficSnapshot = nil
      self.prepared = nil
      self.reasserting = false
      self.chainRecovery = ChainRecoveryPolicy()
      self.packetBridge?.close()
      self.packetBridge = nil
      HyRouteRecordVPNEvent(self.journalPath, "vpn_stopped")
      completionHandler()
    }
  }

  override func handleAppMessage(_ data: Data, completionHandler: ((Data?) -> Void)?) {
    // A restart or a long DNS lookup can occupy the packet worker. The
    // journal has its own file and needs no running Go session.
    if data.count <= 256, let command = try? JSONDecoder().decode(TrafficCommand.self, from: data),
       command.action == .vpnJournal {
      journalQueue.async {
        let path = self.journalPath
        let reply = TrafficJournalTransfer.vpnJournalReply(command, snapshot: &self.vpnJournalSnapshot) {
          Data(HyRouteVPNJournalEvents("", path).utf8)
        }
        completionHandler?(reply)
      }
      return
    }
    worker.async {
      if data.count <= SwitchServerCommand.limit,
         let change = try? PropertyListDecoder().decode(SwitchServerCommand.self, from: data) {
        let changed = self.session != nil && HyRouteSwitchVPNServer(change.switchServerState)
        completionHandler?(Data([changed ? 1 : 0]))
        return
      }
      if data.count <= 256, let command = try? JSONDecoder().decode(TrafficCommand.self, from: data) {
        guard let session = self.session else {
          completionHandler?(nil)
          return
        }
        switch command.action {
        case .trafficStatus:
          if let token = command.transfer {
            self.trafficSnapshot = TrafficJournalTransfer(token: token, snapshot: Data(HyRouteTrafficEvents(session).utf8))
            completionHandler?(self.trafficSnapshot?.page(at: 0))
            return
          }
        case .trafficChunk:
          guard let snapshot = self.trafficSnapshot, snapshot.token == command.transfer,
                let offset = command.offset else {
            completionHandler?(nil)
            return
          }
          completionHandler?(snapshot.page(at: offset))
          return
        case .trafficSet:
          self.trafficLogging = command.enabled == true
          HyRouteSetTrafficLogging(session, self.trafficLogging)
        case .trafficClear:
          HyRouteClearTrafficEvents(session)
          self.trafficSnapshot = nil
        case .vpnJournal: break
        }
        completionHandler?(command.transfer == nil ? Data(HyRouteTrafficEvents(session).utf8) : Data())
        return
      }
      if data.count <= 64 * 1024, let transfer = try? PropertyListDecoder().decode(GeodataTransfer.self, from: data) {
        if transfer.action == .checkRecovery {
          completionHandler?(Self.recoveryStorageAvailable() ? GeodataTransfer.Reply.ready.data : nil)
          return
        }
        guard let pending = self.pendingGeodata, pending.token == transfer.token,
              let receiver = self.geodataReceiver else {
          completionHandler?(nil)
          return
        }
        if transfer.action == .awaitingSnapshot {
          completionHandler?(GeodataTransfer.Reply.ready.data)
          return
        }
        let reply = receiver.receive(transfer)
        completionHandler?(reply?.data)
        if (transfer.action == .begin && reply == .current) || (transfer.action == .finish && reply == .ready) {
          self.pendingGeodata = nil
          self.openWithGeodata(pending.request) { HyRouteInstallVPNGeodataSnapshotFile(receiver.archive.path, $0.path) }
        } else if transfer.action == .cancel {
          self.cancelGeodataStart(.geodataTransfer)
        }
        return
      }
      guard let command = try? JSONDecoder().decode(ProbeCommand.self, from: data) else {
        completionHandler?(nil)
        return
      }
      switch command.action {
      case .upload:
        completionHandler?(self.probeTransfer.append(command))
        return
      case .page:
        completionHandler?(self.probeTransfer.reply(command))
        return
      case .start:
        guard let state = self.probeTransfer.take(command), let scope = command.scope, let id = command.id else {
          completionHandler?(nil)
          return
        }
        if let probe = self.probe { HyRouteCancelProbe(probe) }
        self.probeToken = command.token
        self.probe = HyRouteStartProbe(state, scope, id, self.journalPath)
      case .status:
        guard self.probeToken == command.token else {
          completionHandler?(nil)
          return
        }
      case .cancel:
        self.probeTransfer.cancel(command.token)
        if self.probeToken == command.token {
          if let probe = self.probe { HyRouteCancelProbe(probe) }
          self.probe = nil
          self.probeToken = nil
        }
        completionHandler?(Data())
        return
      }
      let snapshot = self.probe.flatMap { HyRouteProbeSnapshot($0) }
      completionHandler?(snapshot.flatMap { self.probeTransfer.reply(command, snapshot: Data($0.utf8)) })
    }
  }

  private static func recoveryStorageAvailable() -> Bool {
    guard let state = VPNStorage.recoveryState(), !state.isEmpty else { return false }
    if HyRouteVPNGeodataKinds(state).isEmpty { return true }
    guard let directory = VPNStorage.sharedGeodata else { return false }
    return FileManager.default.isReadableFile(atPath: directory.path)
  }

  private static func networkSettings() -> NEPacketTunnelNetworkSettings {
    let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "198.18.0.2")
    let ipv4 = NEIPv4Settings(addresses: ["198.18.0.1"], subnetMasks: ["255.255.255.252"])
    ipv4.includedRoutes = [NEIPv4Route.default()]
    settings.ipv4Settings = ipv4
    let ipv6 = NEIPv6Settings(addresses: ["fd72:cc0d:fe::1"], networkPrefixLengths: [64])
    ipv6.includedRoutes = [NEIPv6Route.default()]
    settings.ipv6Settings = ipv6
    settings.dnsSettings = NEDNSSettings(servers: ["1.1.1.1"])
    settings.mtu = 1400
    return settings
  }

}

// Xray reads datagrams with Darwin's four-byte utun address-family header.
// The socket pair stays inside the extension and uses no IP listener.
private final class PacketBridge {
  let coreFD: Int32
  private let fd: Int32
  private let flow: NEPacketTunnelFlow
  private let queue: DispatchQueue
  private var receiveBuffer = [UInt8](repeating: 0, count: 65_540)
  private var reader: DispatchSourceRead?
  private var closed = false

  init(flow: NEPacketTunnelFlow, queue: DispatchQueue) throws {
    let descriptors = try PacketSocket.makePair()
    fd = descriptors.interface
    coreFD = descriptors.core
    self.flow = flow
    self.queue = queue
  }

  func start() {
    let source = DispatchSource.makeReadSource(fileDescriptor: fd, queue: queue)
    source.setEventHandler { [weak self] in self?.writeToInterface() }
    source.setCancelHandler { [fd] in _ = Darwin.close(fd) }
    reader = source
    source.resume()
    readInterface()
  }

  func close() {
    guard !closed else { return }
    closed = true
    if let reader { reader.cancel() } else { _ = Darwin.close(fd) }
    reader = nil
    _ = Darwin.close(coreFD)
  }

  private func readInterface() {
    flow.readPackets { [weak self] packets, families in
      guard let self else { return }
      self.queue.async { self.forward(packets, families) }
    }
  }

  private func forward(_ packets: [Data], _ families: [NSNumber], from start: Int = 0, retries: Int = 8) {
    guard !closed else { return }
    for index in start..<min(packets.count, families.count) {
      let family = families[index].int32Value
      guard family == AF_INET || family == AF_INET6 else { continue }
      if PacketSocket.send(packets[index], family: family, to: fd) == .retry, retries > 0 {
        // Keep one batch in flight and let the core drain the socket.
        queue.asyncAfter(deadline: .now() + .milliseconds(1)) { [weak self] in
          self?.forward(packets, families, from: index, retries: retries - 1)
        }
        return
      }
    }
    readInterface()
  }

  private func writeToInterface() {
    guard !closed else { return }
    var packets: [Data] = []
    var families: [NSNumber] = []
    let descriptor = fd
    for _ in 0..<64 {
      let count = receiveBuffer.withUnsafeMutableBytes { Darwin.recv(descriptor, $0.baseAddress, $0.count, MSG_DONTWAIT) }
      guard count > 4 else { break }
      let family = Int32(receiveBuffer[3])
      guard family == AF_INET || family == AF_INET6 else { continue }
      packets.append(Data(receiveBuffer[4..<count]))
      families.append(NSNumber(value: family))
    }
    if !packets.isEmpty { _ = flow.writePackets(packets, withProtocols: families) }
  }
}
