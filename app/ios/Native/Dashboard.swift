import NetworkExtension
import SwiftUI

struct Dashboard: View {
  @ObservedObject var client: Client
  @ObservedObject var measurements: SubscriptionMeasurements
  @State private var choosingProfile = false
  @State private var importing = false
  @State private var destination: Destination?

  private enum Destination: Hashable { case recovery, vpnJournal, trafficJournal }

  var body: some View {
    let selectedID = client.state.selected?.id
    return ScrollView {
      VStack(alignment: .leading, spacing: 18) {
        connectionSummary
        if !client.state.subscriptions.isEmpty {
          HyHeading(text: "Серверы")
          LazyVStack(alignment: .leading, spacing: 10) {
            ForEach(client.state.subscriptions) { item in
              DashboardSubscription(client: client, measurements: measurements, item: item, selectedID: selectedID)
            }
          }
        }
      }
      .frame(maxWidth: 640)
      .frame(maxWidth: .infinity)
      .padding(.horizontal, 18)
      .padding(.vertical, 12)
    }
    .accessibilityIdentifier("dashboard-scroll")
    .safeAreaInset(edge: .bottom, spacing: 0) {
      if client.state.selected != nil || client.vpnStatus.isActiveTunnel || client.vpnFailure != nil {
        VStack(alignment: .leading, spacing: 8) {
          if let message = client.vpnFailure {
            Text(message).font(.subheadline).foregroundStyle(HyStyle.failure)
              .fixedSize(horizontal: false, vertical: true)
              .accessibilityIdentifier("dashboard-vpn-error")
          }
          if client.state.selected != nil || client.vpnStatus.isActiveTunnel {
            Button { Task { await client.toggleVPN() } } label: {
              Label(client.vpnStatus.isActiveTunnel ? "Отключить VPN" : "Подключить VPN", systemImage: "power")
            }
            .buttonStyle(HyButton(prominent: !client.vpnStatus.isActiveTunnel))
            .disabled(client.vpnBusy || client.vpnStatus == .disconnecting || client.restartingVPN)
            .accessibilityIdentifier("dashboard-vpn-button")
          }
        }
        .padding(.horizontal, 18)
        .padding(.vertical, 8)
        .frame(maxWidth: 676)
        .frame(maxWidth: .infinity)
        .background(HyStyle.canvas)
      }
    }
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
          Image(systemName: "ellipsis.circle").accessibilityLabel("Журналы и настройки VPN")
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

  private var connectionSummary: some View {
    let active = client.vpnStatus.isActiveTunnel
    let signal = active ? HyStyle.connectionActive : HyStyle.connectionDetail
    return VStack(alignment: .leading, spacing: 12) {
      HStack(spacing: 8) {
        if pending { ProgressView().tint(signal).accessibilityHidden(true) }
        else { Circle().fill(signal).frame(width: 8, height: 8).accessibilityHidden(true) }
        Text(status).font(.subheadline.weight(.semibold))
          .foregroundStyle(signal)
          .fixedSize(horizontal: false, vertical: true)
          .accessibilityIdentifier("dashboard-vpn-status")
      }
      if let profile = client.state.selected {
        let via = client.state.settings.routing.viaProfiles[profile.id].map { client.state.profileTitle($0) }
        Button { choosingProfile = true } label: {
          HStack(spacing: 12) {
            VStack(alignment: .leading, spacing: 4) {
              Text("Основной профиль").font(.footnote).foregroundStyle(HyStyle.connectionDetail)
              Text(profile.displayTitle).font(.title2.weight(.semibold))
                .tracking(-0.4)
                .foregroundStyle(HyStyle.onConnection)
                .fixedSize(horizontal: false, vertical: true)
              Text(profile.serverLabel).font(.footnote).foregroundStyle(HyStyle.connectionDetail)
              if let via {
                Label("Через \(via)", systemImage: "link")
                  .font(.footnote).foregroundStyle(HyStyle.connectionDetail)
                  .fixedSize(horizontal: false, vertical: true)
              }
            }
            Spacer(minLength: 8)
            Image(systemName: "chevron.up.chevron.down").font(.subheadline.weight(.semibold))
              .foregroundStyle(HyStyle.connectionDetail).accessibilityHidden(true)
          }
          .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
          .contentShape(Rectangle())
        }
        .buttonStyle(HyPress())
        .accessibilityLabel("Основной профиль")
        .accessibilityValue(via.map { "\(profile.displayTitle), через \($0)" } ?? profile.displayTitle)
        .accessibilityIdentifier("profilePicker")
      }
      if client.state.selected == nil && !active {
        Text("Добавьте сервер для подключения").font(.title2.weight(.semibold))
          .foregroundStyle(HyStyle.onConnection)
          .fixedSize(horizontal: false, vertical: true)
        Button { importing = true } label: {
          Label("Добавить подписку", systemImage: "plus")
            .font(.body.weight(.semibold)).foregroundStyle(HyStyle.onConnection)
            .frame(minHeight: 44, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(HyPress())
        .accessibilityIdentifier("dashboard-add-first-subscription")
      }
    }
    .padding(16)
    .frame(maxWidth: .infinity, alignment: .leading)
    .background(HyStyle.connection, in: RoundedRectangle(cornerRadius: 16))
  }
}

private struct DashboardSubscription: View {
  @ObservedObject var client: Client
  @ObservedObject var measurements: SubscriptionMeasurements
  let item: Subscription
  let selectedID: String?
  @State private var expansion: Bool?
  @State private var details: VPNProfile?

  var body: some View {
    let available = item.servers.filter { $0.missing != true }
    let expanded = expansion ?? available.contains { $0.id == selectedID }
    let measuring = measurements.request?.subscriptionID == item.id
    return LazyVStack(alignment: .leading, spacing: 0) {
      HStack(spacing: 4) {
        Button { expansion = !expanded } label: {
          HStack(spacing: 9) {
            Image(systemName: expanded ? "chevron.down" : "chevron.right")
              .font(.subheadline.weight(.medium)).foregroundStyle(HyStyle.accent)
              .frame(width: 26).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
              Text(item.name).font(.body.weight(.medium)).foregroundStyle(HyStyle.ink)
                .fixedSize(horizontal: false, vertical: true)
              if let updated = item.refreshedAt, updated > 0 {
                Text(Date(timeIntervalSince1970: Double(updated)).formatted(date: .numeric, time: .standard))
                  .font(.caption2.monospacedDigit()).foregroundStyle(HyStyle.muted)
              } else {
                Text("Доступно \(available.count)").font(.caption).foregroundStyle(HyStyle.muted)
              }
            }
            Spacer(minLength: 0)
          }
          .padding(.leading, 20)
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
            expansion = true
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
      if let message = client.refreshError(item) {
        Text(message)
          .font(.footnote).foregroundStyle(HyStyle.failure)
          .fixedSize(horizontal: false, vertical: true)
          .padding(.horizontal, 14).padding(.bottom, 8)
      }
      if expanded {
        Divider().overlay(HyStyle.stroke).padding(.leading, 55).padding(.trailing, 15)
        if measuring {
          ProgressView().tint(HyStyle.accent).accessibilityLabel("Идёт замер задержки")
            .padding(.horizontal, 15).padding(.vertical, 8)
        }
        if measurements.failedSubscription == item.id {
          Text(measurements.failureMessage).font(.subheadline).foregroundStyle(HyStyle.failure)
            .padding(.horizontal, 15).padding(.vertical, 8)
        }
        if item.usedBytes != nil || item.limitBytes != nil || (item.expiresAt ?? 0) > 0 {
          SubscriptionDetails(item: item, embedded: true)
            .padding(.horizontal, 15).padding(.vertical, 10)
          Divider().overlay(HyStyle.stroke).padding(.horizontal, 15)
        }
        ForEach(available) { profile in
          profileRow(profile)
          Divider().overlay(HyStyle.stroke).padding(.leading, 55).padding(.trailing, 15)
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
    .background(HyStyle.surface, in: RoundedRectangle(cornerRadius: 20))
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
    let selected = selectedID == profile.id
    return HStack(spacing: 0) {
      Button { Task { _ = await client.select(profile.id) } } label: {
        HStack(spacing: 6) {
          ProfileRow(profile: profile, selected: selected, status: best == nil ? delay : nil)
          if let best {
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
        Image(systemName: "info.circle").foregroundStyle(HyStyle.accent)
          .frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .buttonStyle(HyPress())
      .accessibilityLabel("Сведения о сервере \(profile.title)")
      .accessibilityIdentifier("dashboard-info-\(profile.id)")
    }
    .padding(.leading, 8).padding(.trailing, 3).padding(.vertical, 1)
  }
}
