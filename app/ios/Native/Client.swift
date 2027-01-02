import Combine
import CryptoKit
import Foundation
import NetworkExtension
import SwiftUI

private enum CoreError: Error { case invalidResult, missingTunnelExtension }
private struct ClientMessage: LocalizedError {
  let text: String
  var errorDescription: String? { text }
}

private func vpnFingerprint(_ snapshot: String) -> Data? {
  HyRouteRecoveryState(snapshot).map { Data(SHA256.hash(data: Data($0.utf8))) }
}

actor NativeCore {
  static let shared = NativeCore()
  private let store = ClientStore()
  private var subscriptionConfigured = false
  #if targetEnvironment(simulator)
  private var routingFixture: String?

  func loadRoutingFixture() throws -> ClientState {
    let fixture = """
    {"subscriptions":[{"id":"demo","url":"https://example.test/sub","refreshedAt":1795400000,
      "snapshot":{"title":"Тестовая подписка","userInfo":"upload=1073741824; download=2147483648; total=10737418240; expire=1893456000",
      "servers":[
        {"id":"demo-node","name":"Тестовый сервер","host":"192.0.2.2","ports":"443","auth":"fixture"},
        {"id":"demo-entry","name":"Запасной сервер","host":"192.0.2.3","ports":"443","auth":"fixture"},
        {"id":"demo-third","name":"Третий сервер","host":"192.0.2.4","ports":"443","auth":"fixture"}]}}],
      "settings":{"selected":"demo-node","routing":{"defaultAction":"tunnel","rules":[
        {"name":"Сайт без VPN","domains":["example.org"],"action":"direct"},
        {"name":"YouTube через запасной","domains":["domain:youtube.com"],"action":"tunnel","profile":"demo-entry"}
      ],"viaProfiles":{"demo-node":"demo-entry"}}}}
    """
    routingFixture = fixture
    return try view(fixture)
  }
  #endif

  func load() throws -> ClientState {
    configureSubscriptionDevice()
    HyRouteConfigureGeo(try geodataDirectory().path)
    return try view(store.read())
  }

  func geodataDirectory() throws -> URL {
    let folder = try store.prepareDirectory()
    let legacy = folder.appendingPathComponent("geo", isDirectory: true)
    return try VPNStorage.prepareGeodata(legacy: legacy)
  }

  func geodataVersions() throws -> [String: Date] {
    let directory = try geodataDirectory()
    var dates: [String: Date] = [:]
    for name in ["geoip.dat", "geosite.dat"] {
      dates[name] = try? directory.appendingPathComponent(name)
        .resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate
    }
    return dates
  }

  func geodataSnapshot(for state: String) throws -> Data {
    guard !HyRouteVPNGeodataKinds(state).isEmpty else { return Data() }
    guard let data = HyRouteVPNGeodataSnapshot(state, try geodataDirectory().path), !data.isEmpty else {
      throw CoreError.invalidResult
    }
    return data
  }

  func vpnState() throws -> String { try store.read() }

  func prepareRecovery() throws {
    try VPNStorage.saveRecoveryState(store.read(), create: true)
  }

  func clearRecovery() throws { try VPNStorage.clearRecoveryState() }

  func unavailableGeo(in snapshot: String) -> [String] {
    let raw = HyRouteUnavailableGeo(snapshot)
    guard let categories = try? JSONDecoder().decode([String].self, from: Data(raw.utf8)) else { return [] }
    return Set(categories).sorted()
  }

  func journalPath() throws -> String {
    try store.prepareDirectory().appendingPathComponent("vpn-journal.json").path
  }

  func record(_ event: String) {
    if let path = try? journalPath() { HyRouteRecordVPNEvent(path, event) }
  }

  func recordVPNError(_ event: String, source: String, code: Int32) {
    if let path = try? journalPath() { HyRouteRecordVPNError(path, event, source, code) }
  }

  func journal() throws -> [VPNJournalEvent] {
    let raw = HyRouteVPNJournalEvents(try journalPath(), VPNStorage.tunnelJournal)
    return try JSONDecoder().decode([VPNJournalEvent].self, from: Data(raw.utf8))
  }

  func importSubscription(_ input: String) throws -> ClientState {
    let url = URLComponents(string: input)
    let fromURL = url?.scheme?.lowercased() == "https" &&
      !(url?.host?.isEmpty ?? true) && input.rangeOfCharacter(from: .whitespacesAndNewlines) == nil
    var issue: NSString?
    let updated = HyRouteAddSubscriptionWithIssue(try store.read(), input, fromURL, &issue)
    guard let updated else {
      throw ClientMessage(text: (issue as String?) ?? "Не удалось импортировать подписку.")
    }
    return try persist(updated)
  }

  private func configureSubscriptionDevice() {
    guard !subscriptionConfigured else { return }
    let prefs = UserDefaults.standard
    let seed = prefs.string(forKey: "subscriptionDeviceSeed") ?? UUID().uuidString
    prefs.set(seed, forKey: "subscriptionDeviceSeed")
    let version = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? ""
    let os = ProcessInfo.processInfo.operatingSystemVersion
    HyRouteConfigureSubscriptionDevice(version, seed, "iOS", "\(os.majorVersion).\(os.minorVersion).\(os.patchVersion)")
    subscriptionConfigured = true
  }

  func refresh(_ id: String) throws -> ClientState {
    try persist(HyRouteRefreshSubscription(try store.read(), id))
  }

  func autoRefresh(maintenance: NSObject? = nil) async throws -> ClientState {
    let before = try store.read()
    let updated = await Task.detached(priority: .utility) {
      if let maintenance { return HyRouteRefreshWithMaintenance(maintenance, before) }
      return HyRouteAutoRefreshSubscriptions(before)
    }.value
    try Task.checkCancellation()
    let current = try store.read()
    if let updated, updated != current, current == before { return try persist(updated) }
    return try view(current)
  }

  func save(_ settings: ClientSettings) throws -> ClientState {
    let raw = String(decoding: try JSONEncoder().encode(settings), as: UTF8.self)
    var issue: NSString?
    guard let updated = HyRouteSaveSettingsWithIssue(try routingState(), raw, &issue) else {
      throw ClientMessage(text: (issue as String?) ?? "Не удалось сохранить настройки VPN.")
    }
    #if targetEnvironment(simulator)
    if routingFixture != nil {
      routingFixture = updated
      return try view(updated)
    }
    #endif
    return try persist(updated)
  }

  func changeRoutingProfile(_ operation: String, id: String, name: String) throws -> ClientState {
    let before = try routingState()
    var issue: NSString?
    guard let updated = HyRouteChangeRoutingProfile(before, operation, id, name, &issue) else {
      throw ClientMessage(text: (issue as String?) ?? "Не удалось изменить профиль правил.")
    }
    if updated == before { return try view(before) }
    #if targetEnvironment(simulator)
    if routingFixture != nil {
      routingFixture = updated
      return try view(updated)
    }
    #endif
    return try persist(updated)
  }

  func changeServerGroup(id: String, group: ServerGroup?) throws -> ClientState {
    let definition = try group.map { String(decoding: try JSONEncoder().encode($0), as: UTF8.self) } ?? ""
    var issue: NSString?
    guard let result = HyRouteChangeServerGroup(try routingState(), id, definition, &issue) else {
      throw ClientMessage(text: (issue as String?) ?? "Не удалось сохранить группу.")
    }
    #if targetEnvironment(simulator)
    if routingFixture != nil {
      routingFixture = result
      return try view(result)
    }
    #endif
    return try persist(result)
  }

  func checkRoute(_ address: String, ip: String, transport: String) throws -> CheckedRoute {
    var issue: NSString?
    guard let result = HyRouteCheckClientRoute(try routingState(), address, ip, transport, &issue) else {
      throw ClientMessage(text: (issue as String?) ?? "Не удалось проверить маршрут.")
    }
    return try JSONDecoder().decode(CheckedRoute.self, from: Data(result.utf8))
  }

  private func routingState() throws -> String {
    #if targetEnvironment(simulator)
    if let routingFixture { return routingFixture }
    #endif
    return try store.read()
  }

  private func persist(_ raw: String?) throws -> ClientState {
    guard let raw else { throw CoreError.invalidResult }
    let state = try view(raw)
    try store.write(raw)
    do { try VPNStorage.saveRecoveryState(raw, create: false) }
    catch {
      try? VPNStorage.clearRecoveryState()
      record("vpn_recovery_storage_error")
    }
    return state
  }

  private func view(_ raw: String) throws -> ClientState {
    guard let sanitized = HyRouteStateView(raw) else { throw CoreError.invalidResult }
    return try JSONDecoder().decode(ClientState.self, from: Data(sanitized.utf8))
  }
}

@MainActor
final class Client: ObservableObject, VPNCommandTarget {
  private struct PreparedVPNLaunch {
    let state: String
    let geodata: Data
  }

  static let shared = Client()
  private let core = NativeCore.shared
  private var manager: NETunnelProviderManager?
  private var startup: (state: VPNStartup, began: ContinuousClock.Instant)?
  private var watchdog: Task<Void, Never>?
  private var attemptID = UUID()
  private var stoppingVPN = false
  private var mayRetryExtension = false
  private var updatingAutomatically = false
  private var stateRevision = 0
  private var startingFingerprint: Data?
  private var privateTunnelJournal: [VPNJournalEvent] = []
  private var trafficRevision = 0
  private var runningCommand = false
  private var startupReport: UUID?
  @Published private(set) var preferencesPending = false
  @Published private(set) var restartingVPN = false
  @Published private(set) var trafficLogging = UserDefaults.standard.bool(forKey: "vpnTrafficLogging")
  @Published private(set) var trafficEvents: [TrafficEvent] = []
  @Published private(set) var state = ClientState()
  @Published private(set) var ready = false
  @Published private(set) var busy = false
  @Published private(set) var vpnBusy = false
  @Published private(set) var vpnStatus: NEVPNStatus = .invalid
  @Published private(set) var autoReconnect = UserDefaults.standard.bool(forKey: "vpnAutoReconnect")
  @Published private(set) var blockOnDrop = UserDefaults.standard.bool(forKey: "vpnBlockOnDrop")
  @Published var error: String?
  var connectedSince: Date? {
    guard vpnStatus == .connected else { return nil }
    #if targetEnvironment(simulator)
    if let previewStart { return previewStart }
    #endif
    return manager?.connection.connectedDate
  }

  @Published var vpnFailure: String?
  let refreshProblems = PassthroughSubject<(String, String), Never>()
  @Published private(set) var refreshingSubscription: String?
  @Published private var refreshErrors: Set<String> = []

  func load() async {
    if await change("Не удалось открыть хранилище HyRoute.", {
      let snapshot = try await self.core.load()
      self.manager = try? await self.vpnManager()
      return snapshot
    }) {
      syncVPNStatus()
      ready = true
      await checkAppliedSettings()
    }
  }

  func toggleVPN() async {
    guard !runningCommand, !restartingVPN, !vpnBusy, !stoppingVPN else { return }
    vpnFailure = nil
    if vpnStatus.isActiveTunnel { await stopVPN() }
    else { await startVPN() }
  }

  var canApplyVPNChanges: Bool {
    preferencesPending && vpnStatus.isActiveTunnel
  }

  func reconnectVPN() async {
    guard canApplyVPNChanges, !runningCommand, !restartingVPN, !vpnBusy, !stoppingVPN else { return }
    restartingVPN = true
    defer { restartingVPN = false }
    vpnFailure = nil
    guard let prepared = await prepareVPNLaunch() else { return }
    await stopVPN()
    guard vpnFailure == nil else { return }
    do { try await waitForCommandStatus(connected: false) }
    catch { vpnFailure = error.localizedDescription; return }
    await startVPN(prepared: prepared)
  }

  private func stopVPN() async {
    attemptID = UUID()
    let active = vpnStatus.isActiveTunnel
    finishStartup()
    startingFingerprint = nil
    startupReport = nil
    stoppingVPN = active || vpnStatus == .disconnecting
    do {
      if manager?.isOnDemandEnabled == true { try await disarmRecovery() }
    } catch {
      stoppingVPN = false
      vpnFailure = "Не удалось отключить автовосстановление VPN. Повторите попытку."
      return
    }
    if active {
      manager?.connection.stopVPNTunnel()
      await core.record("vpn_stop")
    }
    syncVPNStatus()
  }

  private func startVPN(prepared: PreparedVPNLaunch? = nil) async {
    guard state.selected != nil, !vpnStatus.isActiveTunnel, vpnStatus != .disconnecting else { return }
    attemptID = UUID()
    startupReport = nil
    vpnBusy = true
    defer { vpnBusy = false }
    mayRetryExtension = true
    await core.record("vpn_request")
    await launchVPN(prepared: prepared)
  }

  func runCommand(_ command: VPNCommand) async throws -> VPNCommand.Result {
    guard !runningCommand, !restartingVPN, !vpnBusy, !busy else {
      throw ClientMessage(text: "HyRoute уже меняет настройки или подключение. Повторите команду чуть позже.")
    }
    runningCommand = true
    defer { runningCommand = false }
    error = nil
    vpnFailure = nil
    if !ready { await load() }
    guard ready else { throw ClientMessage(text: error ?? "Не удалось открыть хранилище HyRoute.") }
    if !stoppingVPN && startup == nil {
      manager = try await vpnManager()
    }
    syncVPNStatus()
    return try await command.perform(on: self)
  }

  var commandProfileID: String? { state.selected?.id }

  func startForCommand() async throws {
    guard state.selected != nil else { throw ClientMessage(text: "Добавьте подписку и выберите сервер в HyRoute.") }
    await startVPN()
    if let vpnFailure { throw ClientMessage(text: vpnFailure) }
  }

  func stopForCommand() async throws {
    await stopVPN()
    if let vpnFailure { throw ClientMessage(text: vpnFailure) }
  }

  func selectForCommand(_ id: String) async throws {
    guard state.profiles.contains(where: { $0.id == id }) else {
      throw ClientMessage(text: "Сервер больше недоступен. Выберите другой сервер в команде.")
    }
    if state.settings.selected == id { return }
    guard await select(id, reportError: false) else {
      throw ClientMessage(text: "Не удалось сохранить сервер.")
    }
  }

  func waitForCommandStatus(connected: Bool) async throws {
    let deadline = ContinuousClock.now + .seconds(connected ? 45 : 10)
    while true {
      syncVPNStatus()
      if connected {
        if vpnStatus == .connected { return }
        if startupReport == nil && !vpnBusy, let vpnFailure { throw ClientMessage(text: vpnFailure) }
      } else if vpnStatus == .disconnected || vpnStatus == .invalid {
        return
      }
      guard ContinuousClock.now < deadline else {
        throw ClientMessage(text: connected ? "iOS не подтвердила подключение VPN." : "iOS ещё отключает VPN.")
      }
      try await Task.sleep(for: .milliseconds(200))
    }
  }

  private func prepareVPNLaunch() async -> PreparedVPNLaunch? {
    do {
      let snapshot = try await core.vpnState()
      let unavailableGeo = await core.unavailableGeo(in: snapshot)
      if !unavailableGeo.isEmpty {
        await core.recordVPNError("vpn_geo_local_error", source: "HyRoute", code: Int32(TunnelStartError.geodata.rawValue))
        let shown = unavailableGeo.prefix(4).joined(separator: ", ")
        let extra = unavailableGeo.count > 4 ? " и ещё \(unavailableGeo.count - 4)" : ""
        vpnFailure = "Недоступны категории \(shown)\(extra). В «Правилах» откройте «Настройки», затем «Базы правил». Обновите базы или выберите доступные категории."
        return nil
      }
      do {
        return PreparedVPNLaunch(state: snapshot, geodata: try await core.geodataSnapshot(for: snapshot))
      } catch {
        await logVPNError(error, event: "vpn_geo_bundle_error")
        vpnFailure = "Не удалось подготовить категории GeoSite/GeoIP. Проверьте базы в настройках правил."
      }
    } catch {
      await logVPNError(error, event: "vpn_state_error")
      vpnFailure = "Не удалось прочитать настройки VPN. Подробности в журнале."
    }
    return nil
  }

  private func launchVPN(prepared: PreparedVPNLaunch? = nil) async {
    startingFingerprint = nil
    let launch: PreparedVPNLaunch
    if let prepared { launch = prepared }
    else {
      guard let prepared = await prepareVPNLaunch() else { return }
      launch = prepared
    }
    do {
      do {
        try await requestTunnel(launch)
      } catch let error as NEVPNError where error.code == .configurationStale {
        await core.record("vpn_preferences_stale")
        try await requestTunnel(launch)
      }
      startingFingerprint = vpnFingerprint(launch.state)
      watchStartup()
      await core.record("vpn_handoff")
    } catch CoreError.missingTunnelExtension {
      await core.record("vpn_provider_missing")
      vpnFailure = "В установленной сборке нет Packet Tunnel. При подписи IPA сохраните VPN-расширение."
    } catch let message as ClientMessage {
      vpnFailure = message.text
    } catch {
      await logVPNError(error, event: "vpn_system_error")
      self.vpnFailure = "iOS отклонила запуск VPN. Код \((error as NSError).code). Подробности в журнале."
      syncVPNStatus()
    }
  }

  private func requestTunnel(_ launch: PreparedVPNLaunch) async throws {
    let current = try await vpnManager()
    if !current.isEnabled {
      await core.record("vpn_permission")
      current.isEnabled = true
      try await saveVPNPreferences(current)
    }
    manager = current
    guard let configuration = current.protocolConfiguration as? NETunnelProviderProtocol else {
      throw CoreError.invalidResult
    }

    // A manual start may be offered even if another signing tool gave the
    // application and the provider different access to their shared container.
    let activeStatuses: [NEVPNStatus] = [.connecting, .connected, .reasserting]
    guard let session = current.connection as? NETunnelProviderSession else { throw CoreError.invalidResult }
    guard !activeStatuses.contains(session.status) else { return }

    if autoReconnect {
      do {
        try await core.prepareRecovery()
        let check = GeodataTransfer(action: .checkRecovery, token: UUID())
        guard try await sendGeodataCommand(check, to: session) == .ready else { throw CoreError.invalidResult }
      } catch {
        await core.record("vpn_recovery_storage_error")
        throw ClientMessage(text: "Расширению недоступно хранилище для автозапуска. Отключите автовосстановление в «Защите VPN» и подключитесь вручную.")
      }
    }
    let block = autoReconnect && blockOnDrop
    if current.isOnDemandEnabled != autoReconnect || configuration.includeAllNetworks != block {
      current.isOnDemandEnabled = autoReconnect
      current.onDemandRules = autoReconnect ? [NEOnDemandRuleConnect()] : []
      configuration.includeAllNetworks = block
      configuration.providerConfiguration = ["recovery": autoReconnect]
      current.protocolConfiguration = configuration
      try await saveVPNPreferences(current)
    }
    guard let updatedSession = current.connection as? NETunnelProviderSession else { throw CoreError.invalidResult }
    guard !activeStatuses.contains(updatedSession.status) else { return }
    try await startManualTunnel(launch, with: updatedSession)
  }

  private func startManualTunnel(_ launch: PreparedVPNLaunch, with session: NETunnelProviderSession) async throws {
    let geodata = launch.geodata
    var options: [String: NSObject] = ["state": launch.state as NSString, "trafficLogging": NSNumber(value: trafficLogging)]
    let hints = HyRouteProbeHints()
    if !hints.isEmpty { options["probeHints"] = hints as NSString }
    if geodata.isEmpty {
      try session.startTunnel(options: options)
      return
    }
    if geodata.count <= GeodataTransfer.inlineLimit {
      options["geoSnapshot"] = geodata as NSData
      await core.record("vpn_geo_inline")
      do {
        try session.startTunnel(options: options)
        return
      } catch let error as NEVPNError where error.code == .configurationStale {
        throw error
      } catch {
        await logVPNError(error, event: "vpn_geo_inline_rejected")
        options.removeValue(forKey: "geoSnapshot")
      }
    }

    let token = UUID()
    options["geoTransferToken"] = token.uuidString as NSString
    try session.startTunnel(options: options)
    await core.record("vpn_geo_transfer_after_start")
    do {
      try await waitForGeodataReceiver(token, session: session)
      try await GeodataTransfer.sendSnapshot(geodata, token: token) { command in
        try await self.sendGeodataCommand(command, to: session)
      }
    } catch {
      await logVPNError(error, event: "vpn_geo_transfer_error")
      session.stopTunnel()
      throw ClientMessage(text: "Не удалось передать большой набор категорий запущенному VPN-расширению. Подробности в журнале.")
    }
  }

  private func waitForGeodataReceiver(_ token: UUID, session: NETunnelProviderSession) async throws {
    let check = GeodataTransfer(action: .awaitingSnapshot, token: token)
    var lastError: Error = CoreError.invalidResult
    for _ in 0..<25 {
      do {
        if try await sendGeodataCommand(check, to: session) == .ready { return }
      } catch {
        lastError = error
      }
      try await Task.sleep(for: .milliseconds(200))
    }
    throw lastError
  }

  private func sendGeodataCommand(_ command: GeodataTransfer, to session: NETunnelProviderSession) async throws -> GeodataTransfer.Reply {
    let encoder = PropertyListEncoder()
    encoder.outputFormat = .binary
    let response = try await session.hyRouteMessage(encoder.encode(command))
    guard response.count == 1, let byte = response.first,
          let reply = GeodataTransfer.Reply(rawValue: byte) else { throw CoreError.invalidResult }
    return reply
  }

  private func saveVPNPreferences(_ manager: NETunnelProviderManager) async throws {
    try await manager.saveToPreferences()
    try await manager.loadFromPreferences()
  }

  var canEditVPNRecovery: Bool {
    !vpnBusy && !stoppingVPN && (vpnStatus == .invalid || vpnStatus == .disconnected)
  }

  func setAutoReconnect(_ enabled: Bool) async {
    guard canEditVPNRecovery else { return }
    vpnBusy = true
    defer { vpnBusy = false }
    if enabled && !VPNStorage.canRecover {
      error = "Нет доступа к App Groups. Сохраните разрешение VPN-расширения при подписи IPA."
      return
    }
    if !enabled {
      do { try await disarmRecovery() }
      catch {
        self.error = "Не удалось отключить автовосстановление VPN. Повторите попытку."
        return
      }
    }
    autoReconnect = enabled
    UserDefaults.standard.set(enabled, forKey: "vpnAutoReconnect")
  }

  func setBlockOnDrop(_ enabled: Bool) {
    guard canEditVPNRecovery, autoReconnect else { return }
    blockOnDrop = enabled
    UserDefaults.standard.set(enabled, forKey: "vpnBlockOnDrop")
  }

  private func disarmRecovery() async throws {
    let current = try await vpnManager()
    if current.isOnDemandEnabled {
      current.isOnDemandEnabled = false
      current.onDemandRules = []
      try await saveVPNPreferences(current)
    }
    manager = current
    do { try await core.clearRecovery() }
    catch { await core.record("vpn_recovery_storage_error") }
  }

  func journal() async throws -> (events: [VPNJournalEvent], providerIssue: String?) {
    #if targetEnvironment(simulator)
    if ProcessInfo.processInfo.environment["HYROUTE_LAYOUT_PREVIEW"] == "vpn-log" {
      let now = Int64(Date.now.timeIntervalSince1970 * 1000)
      return ([
        VPNJournalEvent(at: now, message: "VPN подключён"),
        VPNJournalEvent(at: now - 2_000, message: "Запуск передан iOS"),
        VPNJournalEvent(at: now - 4_000, message: "Запрошено подключение VPN")
      ], nil)
    }
    #endif
    let events = try await core.journal()
    var providerIssue: String?
    // A re-signed app may lack the shared group. The provider can serve its
    // private log even after the tunnel has stopped, without starting a VPN.
    if vpnStatus != .invalid, let session = manager?.connection as? NETunnelProviderSession {
      do {
        let raw = try await TrafficCommand.readVPNJournal { try await session.hyRouteMessage($0) }
        try Task.checkCancellation()
        privateTunnelJournal = try JSONDecoder().decode([VPNJournalEvent].self, from: raw)
      } catch {
        try Task.checkCancellation()
        if VPNStorage.tunnelJournal.isEmpty {
          if error is DecodingError || error is TrafficJournalTransfer.InvalidResponse {
            providerIssue = "Получен неполный или повреждённый журнал расширения."
          } else if error is ProviderReply.Unavailable {
            providerIssue = "Расширение VPN не ответило на запрос журнала."
          } else {
            providerIssue = "iOS отклонила запрос журнала расширения (код \((error as NSError).code))."
          }
        }
      }
    }
    var seen = Set<VPNJournalEvent>()
    let recent = (events + privateTunnelJournal).sorted { $0.at > $1.at }
      .filter { seen.insert($0).inserted }.prefix(160)
    return (Array(recent), providerIssue)
  }

  func setTrafficLogging(_ enabled: Bool) async throws {
    if vpnStatus == .connected {
      try await updateTraffic(TrafficCommand(action: .trafficSet, enabled: enabled))
    } else if [.connecting, .reasserting, .disconnecting].contains(vpnStatus) {
      throw ClientMessage(text: "Дождитесь завершения подключения.")
    }
    trafficLogging = enabled
    UserDefaults.standard.set(enabled, forKey: "vpnTrafficLogging")
  }

  func clearTrafficLog() async throws {
    try await updateTraffic(TrafficCommand(action: .trafficClear))
    trafficEvents = []
  }

  func refreshTrafficLog() async throws {
    try await updateTraffic(TrafficCommand(action: .trafficStatus))
  }

  private func updateTraffic(_ command: TrafficCommand) async throws {
    guard vpnStatus == .connected else { return }
    guard let owner = manager, let session = owner.connection as? NETunnelProviderSession else {
      throw CoreError.invalidResult
    }

    let reading = command.action == .trafficStatus
    if !reading { trafficRevision += 1 }
    let revision = trafficRevision
    let attempt = attemptID
    let token = UUID()
    let encoder = JSONEncoder()
    var request = command
    request.transfer = token

    do {
      let first = try await session.hyRouteMessage(encoder.encode(request))
      if reading {
        let response = try await TrafficJournalTransfer.read(first: first) { offset in
          let page = TrafficCommand(action: .trafficChunk, transfer: token, offset: offset)
          return try await session.hyRouteMessage(encoder.encode(page))
        }
        guard !Task.isCancelled, revision == trafficRevision, attempt == attemptID,
              vpnStatus == .connected, manager === owner else { return }
        trafficEvents = try JSONDecoder().decode([TrafficEvent].self, from: response)
      } else if !first.isEmpty && first.first != UInt8(ascii: "[") {
        throw TrafficJournalTransfer.InvalidResponse()
      }
    } catch {
      if reading && (Task.isCancelled || revision != trafficRevision || attempt != attemptID ||
                     vpnStatus != .connected || manager !== owner) { return }
      throw error
    }
  }

  func probeHandle(scope: String, id: String) async throws -> ProbeHandle {
    #if targetEnvironment(simulator)
    if ProcessInfo.processInfo.environment["HYROUTE_UI_TEST"] == "1" {
      if ProcessInfo.processInfo.environment["HYROUTE_FAIL_PROBE"] == "1" {
        throw CoreError.invalidResult
      }
      let profiles = scope != "subscription" ? state.profiles.filter { $0.id == id } :
        state.subscriptions.first { $0.id == id }?.servers.filter { $0.missing != true } ?? []
      let handle = ProbeHandle(snapshot: "", scope: scope, id: id, journal: "", session: nil)
      let rows = profiles.flatMap { profile in
        (0..<(profile.balance == true ? 2 : 1)).map { index in
          ProbeSnapshot.Row(profileId: profile.id, name: profile.title, host: "node\(index + 1).example.test",
                            status: "ok", ms: (scope == "profile" ? 33 : 42) + index,
                            family: "IPv4", udpStatus: scope == "diagnostic" ? "ok" : nil,
                            udpMs: scope == "diagnostic" ? 25 : nil)
        }
      }
      handle.simulatorResult = ProbeSnapshot(done: true, results: rows)
      if scope == "profile", ProcessInfo.processInfo.environment["HYROUTE_SLOW_PROBE"] == "1" {
        handle.simulatorDelay = .seconds(4)
      }
      return handle
    }
    #endif
    let snapshot = try await core.vpnState()
    let journal = try await core.journalPath()
    let session = vpnStatus == .connected ? manager?.connection as? NETunnelProviderSession : nil
    return ProbeHandle(snapshot: snapshot, scope: scope, id: id, journal: journal, session: session)
  }

  func syncVPNStatus() {
    guard let connection = manager?.connection else { return }
    let status = connection.status
    if var observation = startup {
      let outcome = observation.state.observe(status, elapsed: observation.began.duration(to: .now))
      startup = observation
      if outcome == .waiting {
        vpnStatus = .connecting
        return
      }
      finishStartup()
      if outcome == .rejected {
        reportDisconnect(connection, event: "vpn_start_failed", message: "iOS отключила VPN во время запуска. Подробности в журнале.")
      } else if outcome == .timedOut {
        stoppingVPN = true
        connection.stopVPNTunnel()
        vpnFailure = "VPN не запустился за 35 секунд."
        Task { await core.record("vpn_start_timeout") }
      }
    } else if status == .disconnected || status == .invalid {
      if !stoppingVPN && (vpnStatus == .connected || vpnStatus == .reasserting) {
        reportDisconnect(connection, event: "vpn_disconnect", message: "iOS отключила активный VPN. Подробности в журнале.")
      }
      stoppingVPN = false
    }
    if status == .connected, let fingerprint = startingFingerprint {
      startingFingerprint = nil
      UserDefaults.standard.set(fingerprint, forKey: "vpnAppliedFingerprint")
      UserDefaults.standard.removeObject(forKey: "vpnGeodataPending")
      Task { await checkAppliedSettings() }
    } else if status == .connected && vpnStatus != .connected && trafficLogging {
      Task { try? await updateTraffic(TrafficCommand(action: .trafficSet, enabled: true)) }
    }
    if status == .connected && vpnStatus != .connected { vpnFailure = nil }
    vpnStatus = stoppingVPN ? .disconnecting : status
  }

  private func watchStartup() {
    finishStartup()
    startup = (VPNStartup(), .now)
    watchdog = Task { [weak self] in
      while !Task.isCancelled {
        do { try await Task.sleep(for: .milliseconds(250)) } catch { return }
        guard let self, self.startup != nil else { return }
        self.syncVPNStatus()
      }
    }
    syncVPNStatus()
  }

  private func finishStartup() {
    startup = nil
    watchdog?.cancel()
    watchdog = nil
  }

  private func reportDisconnect(_ connection: NEVPNConnection, event: String, message: String) {
    vpnFailure = message
    let attempt = attemptID
    if event == "vpn_start_failed" { startupReport = attempt }
    Task { [weak self] in
      guard let self else { return }
      defer { if self.startupReport == attempt { self.startupReport = nil } }
      await self.core.record(event)
      do {
        try await connection.fetchLastDisconnectError()
      } catch {
        let detail = error as NSError
        let duringStartup = event == "vpn_start_failed"
        let pluginFailed = detail.domain == NEVPNConnectionErrorDomain &&
          NEVPNConnectionError(rawValue: detail.code) == .pluginFailed
        await self.logVPNError(error, event: pluginFailed ? "vpn_ios_plugin_failed" : "vpn_ios_error")
        guard self.attemptID == attempt, self.vpnStatus != .connected else { return }
        if duringStartup, pluginFailed, self.mayRetryExtension,
           self.vpnStatus == .disconnected || self.vpnStatus == .invalid {
          self.mayRetryExtension = false
          self.vpnFailure = nil
          self.vpnBusy = true
          defer { self.vpnBusy = false }
          await self.core.record("vpn_extension_retry")
          await self.launchVPN()
          return
        }
        if detail.domain == TunnelStartError.errorDomain,
           let tunnelError = TunnelStartError(rawValue: detail.code) {
          self.vpnFailure = tunnelError.userMessage
        } else if pluginFailed {
          self.vpnFailure = duringStartup
            ? "VPN-расширение iOS завершилось во время запуска (код \(detail.code))."
            : "VPN-расширение iOS неожиданно завершилось при активном VPN (код \(detail.code))."
        } else {
          self.vpnFailure = message + " Код \(detail.code)."
        }
      }
    }
  }

#if targetEnvironment(simulator)
  func loadRoutingFixture() async -> Bool {
    guard let fixture = try? await core.loadRoutingFixture() else { return false }
    state = fixture
    ready = true
    return true
  }

  private var previewStart: Date?

  func loadLayoutPreview() -> Bool {
    if ProcessInfo.processInfo.environment["HYROUTE_LAYOUT_PREVIEW"] == "empty" {
      ready = true
      return true
    }
    let fixture = """
    {
      "subscriptions": [{"id":"preview","title":"Серверы","canRefresh":true,"refreshedAt":1795400000,
        "usedBytes":5927054868,"limitBytes":21474836480,"expiresAt":1893456000,"servers":[
        {"id":"auto","name":"Автовыбор","protocol":"vless","balance":true,"balanceStrategy":"leastPing"},
        {"id":"fi","name":"🇫🇮 Хельсинки · Северный узел | Hysteria 2","protocol":"hysteria2","transportLabel":"HYSTERIA2 / GECKO / UDP"},
        {"id":"nl","name":"🇳🇱 Амстердам · Резервный сервер | VLESS","protocol":"vless"},
        {"id":"jp","name":"🇯🇵 Токио · Восточная Азия | Hysteria 2","protocol":"hysteria2"},
        {"id":"de","name":"🇩🇪 Франкфурт · Основной европейский сервер | VLESS","protocol":"vless"},
        {"id":"old","name":"Старый сервер","protocol":"vless","missing":true}
      ]}],
      "settings":{"selected":"auto","routing":{"defaultAction":"tunnel","rules":[
        {"action":"direct","domains":["geosite:ru"]},
        {"action":"block","domains":["geosite:category-ads-all"]},
        {"action":"tunnel","domains":["geosite:telegram"],"profile":"old"},
        {"action":"tunnel","domains":["geosite:discord"],"profile":"fi"},
        {"action":"tunnel","domains":["geosite:youtube"]},
        {"action":"direct","domains":["geoip:private"]},
        {"action":"tunnel","domains":["example.test"]},
        {"action":"direct","domains":["example.org"]}
      ],"viaProfiles":{"auto":"old","fi":"jp"}}}
    }
    """
    guard let preview = try? JSONDecoder().decode(ClientState.self, from: Data(fixture.utf8)) else { return false }
    state = preview
    if ProcessInfo.processInfo.environment["HYROUTE_LAYOUT_PREVIEW"] == "connected" {
      state.settings.selected = "fi"
      state.settings.routing.viaProfiles["fi"] = "auto"
      state.settings.routing.viaProfiles["auto"] = nil
      previewStart = Date.now.addingTimeInterval(-760)
      vpnStatus = .connected
    }
    if ProcessInfo.processInfo.environment["HYROUTE_TEST_LOGS"] == "1" ||
        ProcessInfo.processInfo.environment["HYROUTE_LAYOUT_PREVIEW"] == "traffic" {
      let now = Int64(Date.now.timeIntervalSince1970 * 1000)
      trafficLogging = true
      trafficEvents = [
        TrafficEvent(id: 1, flow: 12, time: now, stage: "route", destination: "www.example.test",
                     profile: "Автовыбор", rule: "Основной маршрут", error: nil),
        TrafficEvent(id: 2, flow: 11, time: now - 2_000, stage: "dialError", destination: "api.example.test",
                     profile: "Северный узел", rule: "Проверка API", error: "Тайм-аут соединения")
      ]
    }
    ready = true
    return true
  }
#endif

  private func logVPNError(_ error: Error, event: String) async {
    let detail = error as NSError
    let source = detail.domain == TunnelStartError.errorDomain ? "PacketTunnel" : detail.domain
    await core.recordVPNError(event, source: source, code: Int32(clamping: detail.code))
  }

  private func vpnManager() async throws -> NETunnelProviderManager {
    guard let url = Bundle.main.builtInPlugInsURL?.appendingPathComponent("HyRouteTunnel.appex"),
          let tunnelBundle = Bundle(url: url),
          let providerID = tunnelBundle.bundleIdentifier else { throw CoreError.missingTunnelExtension }
    let managers = try await NETunnelProviderManager.loadAllFromPreferences()
    if let installed = managers.first(where: {
      ($0.protocolConfiguration as? NETunnelProviderProtocol)?.providerBundleIdentifier == providerID
    }) {
      try await installed.loadFromPreferences()
      return installed
    }
    let configuration = NETunnelProviderProtocol()
    configuration.providerBundleIdentifier = providerID
    configuration.serverAddress = "HyRoute"
    let newManager = NETunnelProviderManager()
    newManager.protocolConfiguration = configuration
    newManager.localizedDescription = "HyRoute"
    return newManager
  }

  func importSubscription(_ input: String) async throws {
    guard !busy else { throw ClientMessage(text: "Дождитесь окончания сохранения.") }
    busy = true
    defer { busy = false }
    let updated = try await core.importSubscription(input.trimmingCharacters(in: .whitespacesAndNewlines))
    await applySettingsChange(updated)
  }

  func refreshError(_ item: Subscription) -> String? {
    guard refreshingSubscription != item.id else { return nil }
    if refreshErrors.contains(item.id) { return "Не удалось сохранить обновление. Список сохранён." }
    return item.refreshError
  }

  func refresh(_ id: String) async {
    guard !busy else { return }
    refreshingSubscription = id
    refreshErrors.remove(id)
    let updated = await change("", reportError: false) {
      try await self.core.refresh(id)
    }
    if !updated { refreshErrors.insert(id) }
    refreshingSubscription = nil
    if let item = state.subscriptions.first(where: { $0.id == id }), let issue = refreshError(item) {
      refreshProblems.send((item.name, issue))
    }
  }

  func select(_ id: String, reportError: Bool = true) async -> Bool {
    var next = state.settings
    next.selected = id
    let canSwitch = !preferencesPending && state.selected?.id != id && vpnStatus == .connected &&
      !restartingVPN && !stoppingVPN && !runningCommand
    return await save(next, reportError: reportError, switchServer: canSwitch)
  }

  private func applyServerSelection() async {
    let revision = stateRevision
    guard let session = manager?.connection as? NETunnelProviderSession, session.status == .connected,
          let raw = try? await core.vpnState(), revision == stateRevision,
          let snapshot = HyRouteRecoveryState(raw), let fingerprint = vpnFingerprint(raw) else { return }
    let encoder = PropertyListEncoder()
    encoder.outputFormat = .binary
    guard let message = try? encoder.encode(SwitchServerCommand(switchServerState: snapshot)),
          message.count <= SwitchServerCommand.limit,
          let reply = try? await session.hyRouteMessage(message), reply == Data([1]),
          session.status == .connected, manager?.connection === session else { return }
    UserDefaults.standard.set(fingerprint, forKey: "vpnAppliedFingerprint")
    await checkAppliedSettings()
  }

  func saveRouting(_ routing: Routing, reportError: Bool = true) async -> Bool {
    var next = state.settings
    next.routing = routing
    next.selected = state.selected?.id
    return await save(next, reportError: reportError)
  }

  func saveChain(exit: String, entry: String?, makePrimary: Bool = false) async throws {
    guard !busy else { throw ClientMessage(text: "Дождитесь окончания сохранения.") }
    busy = true
    defer { busy = false }
    var settings = state.settings
    settings.routing.viaProfiles[exit] = entry
    settings.selected = makePrimary && entry != nil ? exit : state.selected?.id
    do {
      let updated = try await core.save(settings)
      await applySettingsChange(updated)
    } catch let message as ClientMessage {
      throw message
    } catch {
      throw ClientMessage(text: "Не удалось записать цепочку в хранилище HyRoute.")
    }
  }

  func saveSplitDNS(_ settings: SplitDNS?) async -> Bool {
    var next = state.settings
    next.splitDNS = settings
    return await save(next, reportError: false)
  }

  func changeServerGroup(id: String, group: ServerGroup?) async throws {
    guard !busy else { throw ClientMessage(text: "Дождитесь окончания сохранения.") }
    busy = true
    defer { busy = false }
    let updated = try await core.changeServerGroup(id: id, group: group)
    await applySettingsChange(updated)
  }

  func changeRoutingProfile(_ operation: String, id: String = "", name: String = "") async throws {
    guard !busy else { throw ClientMessage(text: "Дождитесь окончания сохранения.") }
    busy = true
    defer { busy = false }
    let updated = try await core.changeRoutingProfile(operation, id: id, name: name)
    await applySettingsChange(updated)
  }

  func checkRoute(_ address: String, ip: String, transport: String) async throws -> CheckedRoute {
    try await core.checkRoute(address, ip: ip, transport: transport)
  }

  func geoTags(update: Bool) async throws -> [String] {
    let snapshot = update ? try await core.vpnState() : ""
    let previous = update ? (try? await core.geodataVersions()) : nil
    let tags = try await Task.detached(priority: .utility) {
      if update && !HyRouteUpdateGeoForState(snapshot) { throw CoreError.invalidResult }
      guard let tags = HyRouteGeoTags() else { throw CoreError.invalidResult }
      return try JSONDecoder().decode([String].self, from: Data(tags.utf8))
    }.value
    if update, previous != (try? await core.geodataVersions()) { markGeodataChanged(snapshot) }
    return tags
  }

  func geoSources() async throws -> [String: String] {
    try await Task.detached(priority: .utility) {
      guard let raw = HyRouteGeoSettings() else { throw CoreError.invalidResult }
      return try JSONDecoder().decode([String: String].self, from: Data(raw.utf8))
    }.value
  }

  func saveGeoSource(_ kind: String, address: String) async -> Bool {
    await Task.detached(priority: .utility) { HyRouteSetGeoSource(kind, address) }.value
  }

  func importGeoFile(_ kind: String, file: URL) async -> Bool {
    guard let snapshot = try? await core.vpnState() else { return false }
    let installed = await Task.detached(priority: .utility) {
      let scoped = file.startAccessingSecurityScopedResource()
      defer { if scoped { file.stopAccessingSecurityScopedResource() } }
      var coordinationError: NSError?
      var installed = false
      NSFileCoordinator().coordinate(readingItemAt: file, options: [], error: &coordinationError) { item in
        installed = HyRouteImportGeoFileForState(kind, item.path, snapshot)
      }
      return coordinationError == nil && installed
    }.value
    if installed { markGeodataChanged(snapshot) }
    return installed
  }

  func refreshAutomatically() async {
    guard ready, !updatingAutomatically, !busy else { return }
    updatingAutomatically = true
    defer { updatingAutomatically = false }
    let revision = stateRevision
    if let snapshot = try? await core.autoRefresh(), !busy, stateRevision == revision {
      let previous = state.subscriptions
      await applySettingsChange(snapshot)
      for item in snapshot.subscriptions {
        guard let message = item.refreshError,
              let old = previous.first(where: { $0.id == item.id }),
              item.attemptedAt != old.attemptedAt || old.refreshError != message else { continue }
        refreshProblems.send((item.name, message))
      }
    }
    if !Task.isCancelled, let snapshot = try? await core.vpnState() {
      let previous = try? await core.geodataVersions()
      let updated = await Task.detached(priority: .utility) { HyRouteAutoUpdateGeoForState(snapshot) }.value
      if updated, previous != (try? await core.geodataVersions()) { markGeodataChanged(snapshot) }
    }
  }

  private func markGeodataChanged(_ snapshot: String) {
    guard [.connected, .reasserting, .connecting].contains(vpnStatus),
          !HyRouteVPNGeodataKinds(snapshot).isEmpty else { return }
    UserDefaults.standard.set(true, forKey: "vpnGeodataPending")
    preferencesPending = true
  }

  private func applySettingsChange(_ updated: ClientState) async {
    for item in updated.subscriptions where refreshErrors.contains(item.id) {
      if let previous = state.subscriptions.first(where: { $0.id == item.id }),
         item.completedRefresh(after: previous) {
        refreshErrors.remove(item.id)
      }
    }
    state = updated
    stateRevision += 1
    await checkAppliedSettings()
  }

  private func checkAppliedSettings() async {
    let revision = stateRevision
    guard let raw = try? await core.vpnState(), revision == stateRevision else { return }
    let saved = startingFingerprint ?? UserDefaults.standard.data(forKey: "vpnAppliedFingerprint")
    preferencesPending = UserDefaults.standard.bool(forKey: "vpnGeodataPending") ||
      (saved != nil && vpnFingerprint(raw) != saved)
  }

  private func save(_ settings: ClientSettings, reportError: Bool = true, switchServer: Bool = false) async -> Bool {
    await change("Не удалось сохранить. Проверьте адреса, порты и цепочки профилей.", reportError: reportError, switchServer: switchServer) {
      try await self.core.save(settings)
    }
  }

  private func change(_ failure: String, reportError: Bool = true, switchServer: Bool = false, _ operation: () async throws -> ClientState) async -> Bool {
    guard !busy else { return false }
    busy = true
    defer { busy = false }
    do {
      let updated = try await operation()
      await applySettingsChange(updated)
      if switchServer && preferencesPending { await applyServerSelection() }
      return true
    } catch {
      if reportError { self.error = failure }
      return false
    }
  }
}
