import NetworkExtension
import SwiftUI

struct Dashboard: View {
  @ObservedObject var client: Client
  @ObservedObject var measurements: SubscriptionMeasurements
  @State private var choosingProfile = false
  @State private var importing = false
  @State private var destination: Destination?

  private enum Destination: Hashable { case recovery, vpnJournal, trafficJournal }

  let isCurrent: Bool
  @Environment(\.dynamicTypeSize) private var typeSize
  @Environment(\.accessibilityReduceMotion) private var reduceMotion
  @Environment(\.accessibilityVoiceOverEnabled) private var voiceOver
  @State private var expansions: [String: Bool] = [:]
  @State private var notice: Notice?

  private struct Notice: Identifiable {
    let id = UUID()
    let title: String
    let message: String
  }

  var body: some View {
    let selected = client.state.selected
    let items = client.state.subscriptions
    let showPower = selected != nil || client.vpnStatus.isActiveTunnel
    let compact = typeSize >= .xxLarge
    return VStack(spacing: 0) {
      if compact && showPower {
        powerControl(compact: true).padding(.horizontal, 18).padding(.vertical, 6)
      }
      ScrollView {
        VStack(spacing: 0) {
          if showPower && !compact {
            powerControl(compact: false).padding(.vertical, 12)
          }
          if let selected {
            profilePicker(selected)
          } else if !showPower {
            emptyState
          }
          if !items.isEmpty {
            listActions(items, selected: selected)
            LazyVStack(alignment: .leading, spacing: 10) {
              ForEach(items) { item in
                DashboardSubscription(client: client, measurements: measurements,
                  item: item, selectedID: selected?.id,
                  expanded: expansion(item, selected: selected?.id), report: showNotice)
              }
            }
          }
        }
        .frame(maxWidth: 640)
        .frame(maxWidth: .infinity)
        .padding(.horizontal, 14)
        .padding(.bottom, 16)
      }
      .accessibilityIdentifier("dashboard-scroll")
    }
    .overlay(alignment: .top) {
      if let notice {
        banner(notice)
          .id(notice.id)
          .transition(reduceMotion ? .opacity : .move(edge: .top).combined(with: .opacity))
          .task(id: notice.id) {
            UIAccessibility.post(notification: .announcement, argument: "\(notice.title). \(notice.message)")
            do { try await Task.sleep(for: .seconds(voiceOver || typeSize.isAccessibilitySize ? 10 : 5)) }
            catch { return }
            if self.notice?.id == notice.id { self.notice = nil }
          }
      }
    }
    .animation(reduceMotion ? nil : .easeInOut(duration: 0.22), value: notice?.id)
    .onChange(of: isCurrent) { if !$0 { notice = nil } }
    .onReceive(client.$vpnFailure) { message in
      if let message { showNotice("VPN", message) }
      else if notice?.title == "VPN" { notice = nil }
    }
    .onReceive(client.refreshProblems) { showNotice($0.0, $0.1) }
    .onReceive(measurements.problems) { showNotice($0.0, $0.1) }
    .onChange(of: measurements.request?.token) { if $0 != nil { notice = nil } }
    .hyScreen()
    .navigationTitle("HyRoute")
    .navigationBarTitleDisplayMode(.inline)
    .toolbar {
      ToolbarItem(placement: .navigationBarLeading) {
        Menu {
          Button { destination = .vpnJournal } label: { Label("Журнал VPN", systemImage: "list.bullet.rectangle") }
            .accessibilityIdentifier("vpn-journal")
          Button { destination = .trafficJournal } label: { Label("Журнал подключений", systemImage: "waveform.path") }
            .accessibilityIdentifier("traffic-journal")
          Button { destination = .recovery } label: { Label("Защита VPN", systemImage: "shield") }
        } label: {
          Image(systemName: "gearshape").accessibilityLabel("Журналы и настройки VPN")
        }
        .accessibilityIdentifier("dashboard-settings")
      }
      ToolbarItem(placement: .primaryAction) {
        Button { importing = true } label: {
          Image(systemName: "plus").accessibilityLabel("Добавить подписку")
        }
        .accessibilityIdentifier("dashboard-import")
      }
    }
    .navigationDestination(isPresented: Binding(
      get: { destination != nil }, set: { if !$0 { destination = nil } }
    )) {
      switch destination {
      case .vpnJournal: VPNJournalPage(client: client)
      case .trafficJournal: TrafficJournalPage(client: client)
      case .recovery: VPNRecoveryPage(client: client)
      case nil: EmptyView()
      }
    }
    .sheet(isPresented: $choosingProfile) { ProfilePicker(client: client) }
    .sheet(isPresented: $importing) { ImportSheet(client: client) }
  }

  private var status: String {
    if client.vpnBusy { return "Запуск VPN…" }
    switch client.vpnStatus {
    case .connected: return "VPN включён"
    case .connecting: return "Подключение…"
    case .reasserting: return "Восстанавливаем VPN…"
    case .disconnecting: return "Отключение…"
    default: return "VPN выключен"
    }
  }

  private var pending: Bool {
    client.vpnBusy || [.connecting, .disconnecting, .reasserting].contains(client.vpnStatus)
  }

  private func showNotice(_ title: String, _ message: String) {
    guard isCurrent else { return }
    notice = Notice(title: title, message: message)
  }

  private func banner(_ notice: Notice) -> some View {
    HStack(alignment: .top, spacing: 10) {
      Image(systemName: "exclamationmark.circle.fill")
        .foregroundStyle(HyStyle.failure).accessibilityHidden(true).padding(.top, 12)
      VStack(alignment: .leading, spacing: 3) {
        Text(notice.title).font(.subheadline.weight(.semibold)).lineLimit(1)
        Text(notice.message).font(.subheadline).fixedSize(horizontal: false, vertical: true)
          .accessibilityIdentifier("dashboard-error")
      }
      .padding(.vertical, 10)
      .foregroundStyle(HyStyle.ink)
      .frame(maxWidth: .infinity, alignment: .leading)
      Button { self.notice = nil } label: {
        Image(systemName: "xmark").font(.subheadline.weight(.medium))
          .foregroundStyle(HyStyle.muted).frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .accessibilityLabel("Закрыть сообщение")
      .accessibilityIdentifier("dashboard-dismiss-error")
    }
    .padding(.leading, 14)
    .frame(maxWidth: 640)
    .background(HyStyle.surface, in: RoundedRectangle(cornerRadius: 16))
    .overlay(RoundedRectangle(cornerRadius: 16).stroke(HyStyle.stroke))
    .shadow(color: .black.opacity(0.18), radius: 12, y: 5)
    .padding(.horizontal, 14).padding(.top, 6)
  }

  private func powerControl(compact: Bool) -> some View {
    let active = client.vpnStatus.isActiveTunnel
    let color = active ? Color(red: 0.20, green: 0.38, blue: 0.83) : HyStyle.inset
    let diameter: CGFloat = compact ? 58 : 148
    let layout = compact ? AnyLayout(HStackLayout(spacing: 16)) : AnyLayout(VStackLayout(spacing: 6))
    return ZStack {
      layout {
        if compact { Color.clear.frame(width: diameter, height: diameter) }
        else { Color.clear.frame(width: 1, height: 36) }
        VStack(spacing: 2) {
          Text(status).font(.subheadline.weight(.semibold))
            .multilineTextAlignment(.center)
            .accessibilityIdentifier("dashboard-vpn-status")
          if let start = client.connectedSince {
            Text(start, style: .timer).font(.subheadline.monospacedDigit())
              .multilineTextAlignment(.center).accessibilityIdentifier("dashboard-duration")
          }
        }
        .foregroundStyle(active && !compact ? Color.white : HyStyle.ink)
        .dynamicTypeSize(...DynamicTypeSize.accessibility2)
        .frame(maxWidth: compact ? .infinity : diameter - 12)
      }
      .frame(width: compact ? nil : diameter, height: compact ? nil : diameter)
      .allowsHitTesting(false)
      .background(alignment: compact ? .leading : .center) {
        Button { Task { await client.toggleVPN() } } label: {
          ZStack {
            Circle().fill(color.gradient)
              .overlay(Circle().strokeBorder(HyStyle.accent.opacity(0.24), lineWidth: 1))
            Group {
              if pending { ProgressView().tint(active ? .white : HyStyle.accent) }
              else { Image(systemName: "power").font(.system(size: compact ? 25 : 31, weight: .medium)) }
            }
            .foregroundStyle(active ? .white : HyStyle.accent)
            .offset(y: compact ? 0 : -22)
          }
          .frame(width: diameter, height: diameter)
          .background(Circle().fill(color.opacity(0.18)).padding(compact ? -4 : -10))
          .overlay(Circle().stroke(HyStyle.accent.opacity(0.16)).padding(compact ? -5 : -18))
          .contentShape(Circle())
        }
        .buttonStyle(HyPress())
        .disabled(client.vpnBusy || client.vpnStatus == .disconnecting || client.restartingVPN)
        .accessibilityLabel(active ? "Отключить VPN" : "Подключить VPN")
        .accessibilityIdentifier("dashboard-vpn-button")
      }
      .padding(compact ? 5 : 18)
    }
  }

  private func profilePicker(_ profile: VPNProfile) -> some View {
    let via = client.state.settings.routing.viaProfiles[profile.id].map { client.state.profileTitle($0) }
    return Button { choosingProfile = true } label: {
      VStack(spacing: 3) {
        HStack(spacing: 7) {
          Text(profile.displayTitle).font(.headline).foregroundStyle(HyStyle.ink)
            .lineLimit(typeSize.isAccessibilitySize ? nil : 2)
          Image(systemName: "chevron.up.chevron.down").font(.caption.weight(.semibold))
            .foregroundStyle(HyStyle.accent).accessibilityHidden(true)
        }
        Text(via.map { "Через \($0)" } ?? profile.transport)
          .font(.subheadline).foregroundStyle(HyStyle.muted)
          .lineLimit(typeSize.isAccessibilitySize ? nil : 2)
      }
      .multilineTextAlignment(.center)
      .frame(maxWidth: .infinity, minHeight: 44).contentShape(Rectangle())
    }
    .buttonStyle(HyPress())
    .accessibilityLabel("Основной профиль")
    .accessibilityValue(via.map { "\(profile.displayTitle), через \($0)" } ?? profile.displayTitle)
    .accessibilityIdentifier("profilePicker")
    .padding(.vertical, 4)
  }

  private var emptyState: some View {
    VStack(spacing: 12) {
      Image(systemName: "power").font(.largeTitle).foregroundStyle(HyStyle.muted)
      Text(status).font(.headline).accessibilityIdentifier("dashboard-vpn-status")
      Text("Добавьте сервер для подключения").foregroundStyle(HyStyle.muted)
      Button { importing = true } label: { Label("Добавить подписку", systemImage: "plus") }
        .buttonStyle(HyButton()).accessibilityIdentifier("dashboard-add-first-subscription")
    }
    .multilineTextAlignment(.center).padding(.vertical, 32)
  }

  private func expansion(_ item: Subscription, selected: String?) -> Binding<Bool> {
    Binding(get: { expansions[item.id] ?? item.servers.contains { $0.id == selected } },
            set: { expansions[item.id] = $0 })
  }

  private func listActions(_ items: [Subscription], selected: VPNProfile?) -> some View {
    let anyOpen = items.contains { expansion($0, selected: selected?.id).wrappedValue }
    let layout = typeSize.isAccessibilitySize ? AnyLayout(VStackLayout(alignment: .leading, spacing: 0))
                                             : AnyLayout(HStackLayout(spacing: 8))
    return layout {
      if let selected, let item = items.first(where: { $0.servers.contains { $0.id == selected.id } }) {
        let testing = measurements.request?.target == selected.id
        let delay = measurements.results[selected.id]?.compactMap(\.ms).min()
        Button {
          if testing { measurements.cancel() }
          else {
            expansions[item.id] = true
            measurements.start(item, profile: selected)
          }
        } label: {
          Text(testing ? "Остановить замер" : delay.map { "Проверить · \($0) мс" } ?? "Проверить соединение")
            .monospacedDigit()
            .frame(minHeight: 44).contentShape(Rectangle())
        }
        .disabled(!testing && (client.busy || measurements.request != nil || pending))
        .accessibilityLabel(testing ? "Остановить замер" : "Проверить соединение")
        .accessibilityValue(delay.map { "\($0) мс" } ?? "")
        .accessibilityIdentifier("dashboard-probe-current")
      }
      if !typeSize.isAccessibilitySize { Spacer(minLength: 0) }
      Button {
        for item in items { expansions[item.id] = !anyOpen }
      } label: {
        Text(anyOpen ? "Свернуть все" : "Развернуть все")
          .frame(minHeight: 44).contentShape(Rectangle())
      }
      .accessibilityIdentifier("dashboard-toggle-all")
    }
    .frame(maxWidth: .infinity, alignment: .leading)
    .font(.footnote.weight(.medium)).buttonStyle(HyPress()).foregroundStyle(HyStyle.accent)
    .padding(.horizontal, 6).padding(.top, 4)
  }
}

private struct DashboardSubscription: View {
  @ObservedObject var client: Client
  @ObservedObject var measurements: SubscriptionMeasurements
  let item: Subscription
  let selectedID: String?
  @Binding var expanded: Bool
  let report: (String, String) -> Void
  @State private var details: VPNProfile?

  var body: some View {
    let available = item.servers.filter { $0.missing != true }
    let measuring = measurements.request?.subscriptionID == item.id
    return LazyVStack(alignment: .leading, spacing: 0) {
      HStack(spacing: 4) {
        Button { expanded.toggle() } label: {
          HStack(spacing: 9) {
            Image(systemName: expanded ? "chevron.down" : "chevron.right")
              .font(.subheadline.weight(.medium)).foregroundStyle(HyStyle.accent)
              .frame(width: 26).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
              Text(item.name).font(.body.weight(.medium)).foregroundStyle(HyStyle.ink)
                .fixedSize(horizontal: false, vertical: true)
              Text("Доступно \(available.count)").font(.caption).foregroundStyle(HyStyle.muted)
            }
            Spacer(minLength: 0)
          }
          .padding(.leading, 12)
          .frame(minHeight: 46).contentShape(Rectangle())
        }
        .buttonStyle(HyPress())
        .accessibilityIdentifier("dashboard-subscription-\(item.id)")
        .accessibilityValue(expanded ? "Развёрнута" : "Свёрнута")
        if item.canRefresh == true {
          Button { Task { await client.refresh(item.id) } } label: {
            Group {
              if client.refreshingSubscription == item.id { ProgressView() }
              else { Image(systemName: "arrow.clockwise").font(.subheadline.weight(.semibold)) }
            }
            .foregroundStyle(HyStyle.accent).frame(width: 44, height: 44)
            .contentShape(Rectangle())
          }
          .buttonStyle(HyPress())
          .disabled(client.busy || measuring)
          .accessibilityLabel("Обновить подписку \(item.name)")
        }
        Button {
          if measuring { measurements.cancel() }
          else {
            expanded = true
            measurements.start(item)
          }
        } label: {
          Image(systemName: measuring ? "stop.circle" : "speedometer").font(.subheadline.weight(.semibold))
            .foregroundStyle(HyStyle.accent).frame(width: 44, height: 44)
            .contentShape(Rectangle())
        }
        .buttonStyle(HyPress())
        .disabled(!measuring && (client.busy || measurements.request != nil || available.isEmpty))
        .accessibilityLabel(measuring ? "Остановить замер" : "Проверить серверы \(item.name)")
        .accessibilityIdentifier("dashboard-probe-\(item.id)")
      }
      .padding(.vertical, 5)
      if expanded {
        Divider().overlay(HyStyle.stroke).padding(.leading, 55).padding(.trailing, 15)
        if measuring {
          ProgressView().tint(HyStyle.accent).accessibilityLabel("Идёт замер задержки")
            .padding(.horizontal, 15).padding(.vertical, 8)
        }
        if item.usedBytes != nil || item.limitBytes != nil || (item.expiresAt ?? 0) > 0 {
          SubscriptionDetails(item: item, embedded: true)
            .padding(.horizontal, 15).padding(.vertical, 10)
          Divider().overlay(HyStyle.stroke).padding(.horizontal, 15)
        }
        ForEach(available) { profile in
          profileRow(profile)
          Divider().overlay(HyStyle.stroke).padding(.horizontal, 15)
        }
        NavigationLink {
          SubscriptionPage(client: client, id: item.id, measurements: measurements)
        } label: {
          HStack(spacing: 8) {
            Text("Серверы и отдельные замеры").font(.subheadline.weight(.medium))
            Spacer(minLength: 0)
            Image(systemName: "chevron.right").font(.caption.weight(.semibold)).accessibilityHidden(true)
          }
          .foregroundStyle(HyStyle.accent)
          .frame(minHeight: 44)
          .contentShape(Rectangle())
        }
        .buttonStyle(HyPress())
        .accessibilityIdentifier("dashboard-server-details-\(item.id)")
        .padding(.horizontal, 15)
      }
    }
    .background(HyStyle.surface, in: RoundedRectangle(cornerRadius: 16))
    .sheet(item: $details) { profile in
      NavigationStack {
        List {
          Section {
            Text(profile.title).font(.headline)
            Text(profile.serverLabel)
            if let host = profile.host, !host.isEmpty {
              LabeledContent("Адрес", value: host).textSelection(.enabled)
            }
            if let rows = measurements.results[profile.id], !rows.isEmpty {
              LabeledContent("HTTPS", value: profile.balance == true ? ProbeSnapshot.groupLabel(rows) : rows[0].label)
              if let value = rows[0].udpLabel {
                LabeledContent("UDP · DNS", value: value)
              }
              if profile.balance != true, let family = rows[0].family {
                LabeledContent("Адрес сервера", value: (rows[0].attempts ?? 1) > 1 ? "\(family) · вторая попытка" : family)
              }
            }
          }
          Button {
            details = nil
            measurements.start(item, profile: profile)
          } label: {
            Label(profile.balance == true ? "Проверить узлы группы" : "Проверить задержку", systemImage: "speedometer")
          }
          .disabled(client.busy || measurements.request != nil)
          if profile.transport == "Hysteria 2" {
            Section {
              if measurements.request?.target == profile.id {
                Button("Остановить проверку", role: .cancel) { measurements.cancel() }
              } else {
                Button {
                  measurements.start(item, profile: profile, diagnostic: true)
                } label: {
                  Label("Проверить HTTPS и UDP", systemImage: "network")
                }
                .disabled(client.busy || measurements.request != nil)
              }
              if measurements.failedSubscription == item.id {
                Text(measurements.failureMessage).foregroundStyle(.secondary)
              }
            } footer: {
              Text("После ответа HTTPS отправим через этот сервер тестовый DNS-запрос к 1.1.1.1. Настройки VPN не изменятся.")
            }
          }
        }
        .navigationTitle("Сведения о сервере")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Готово") { details = nil } } }
      }
      .presentationDetents([.medium, .large])
    }
  }

  private func profileRow(_ profile: VPNProfile) -> some View {
    let rows = measurements.results[profile.id] ?? []
    let delay = profile.balance == true && !rows.isEmpty ? ProbeSnapshot.groupLabel(rows) : rows.first?.label
    let best = rows.compactMap(\.ms).min()
    let running = rows.contains { ["pending", "running"].contains($0.status) }
    let selected = selectedID == profile.id
    return HStack(spacing: 0) {
      Button {
        Task {
          if !(await client.select(profile.id, reportError: false)) {
            report("Основной профиль", "Не удалось выбрать сервер. Проверьте настройки цепочки.")
          }
        }
      } label: {
        HStack(spacing: 6) {
          ProfileRow(profile: profile, selected: selected, compact: true)
          if running {
            ProgressView().accessibilityHidden(true)
          } else if let best {
            Text("\(best) мс").font(.caption.monospacedDigit()).foregroundStyle(HyStyle.success)
              .fixedSize().accessibilityHidden(true)
          }
        }
        .frame(minHeight: 49).contentShape(Rectangle())
      }
      .buttonStyle(HyPress())
      .disabled(client.busy)
      .accessibilityAddTraits(selected ? .isSelected : [])
      .accessibilityIdentifier("dashboard-profile-\(profile.id)")
      .accessibilityValue(delay ?? "")
      Button { details = profile } label: {
        let failed = best == nil && !running && delay != nil
        Image(systemName: failed ? "exclamationmark.circle" : "chevron.right")
          .font(failed ? .body : .footnote.weight(.medium))
          .foregroundStyle(failed ? HyStyle.failure : HyStyle.muted)
          .frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .buttonStyle(HyPress())
      .accessibilityLabel("Сведения о сервере \(profile.title)")
      .accessibilityIdentifier("dashboard-info-\(profile.id)")
    }
    .padding(.leading, 15).padding(.trailing, 3).padding(.vertical, 1)
  }
}
