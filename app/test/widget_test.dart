import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:hyroute_mobile/core.dart';
import 'package:hyroute_mobile/main.dart';
import 'package:hyroute_mobile/network_tools.dart';

class _TestCore implements ClientCore {
  String? configuration;
  String? input;
  bool rejectSave = false;
  bool failImport = false;
  var state = const ClientState();

  @override
  bool get supportsAndroidRules => true;

  @override
  Future<ClientState> loadState() async => state;

  @override
  Future<List<String>> geoTags() async => ['geosite:youtube', 'geoip:ru'];

  @override
  Future<void> updateGeo() async {}

  @override
  Future<Map<String, String>> launchableApps() async => {
    'org.example.app': 'Тестовый браузер',
  };

  @override
  Future<ClientState> refreshSubscription(String id) async {
    final old = state.subscriptions.single;
    expect(id, old.id);
    return state = ClientState(
      settings: state.settings,
      subscriptions: [
        Subscription(
          id: old.id,
          title: old.title,
          canRefresh: true,
          servers: [
            const Server(
              id: 'auto',
              name: '⚡️ Автовыбор',
              protocol: 'VLESS · leastPing',
              balance: true,
            ),
            ...old.servers,
          ],
        ),
      ],
    );
  }

  @override
  Future<ClientState> importSubscription(String input) async {
    this.input = input;
    if (failImport) throw PlatformException(code: "invalid");
    const subscription = Subscription(
      id: 'test',
      canRefresh: true,
      title: 'Тестовая подписка',
      servers: [
        Server(id: 'nl', name: 'Нидерланды', protocol: 'Hysteria 2'),
        Server(id: 'fi', name: 'Финляндия', protocol: 'VLESS'),
      ],
    );
    return state = ClientState(
      subscriptions: [...state.subscriptions, subscription],
      settings: state.settings,
    );
  }

  @override
  Future<void> saveSettings(ClientSettings settings) async {
    if (rejectSave) throw PlatformException(code: 'core');
    configuration = jsonEncode(settings.toJson()['routing']);
    state = ClientState(subscriptions: state.subscriptions, settings: settings);
  }
}

class _DiagnosticsTestCore extends _TestCore
    implements VPNControl, DiagnosticsControl {
  final probes = <(String, String)>[];

  @override
  bool get vpnAvailable => true;

  @override
  Future<String> vpnStatus() async => 'off';

  @override
  Future<void> startVpn() async {}

  @override
  Future<void> stopVpn() async {}

  @override
  Future<List<String>> vpnJournal() async => ['00:00:01  VPN отключён'];

  @override
  Future<ProbeSnapshot> startProbe(String scope, String id) {
    probes.add((scope, id));
    return probeStatus();
  }

  @override
  Future<ProbeSnapshot> probeStatus() async {
    final (scope, id) = probes.last;
    return ProbeSnapshot(true, [
      {
        'profileId': scope == 'subscription' ? 'fi' : id,
        'name': 'Узел',
        'host': 'vpn.example',
        'status': 'ok',
        'ms': 42,
        if (scope == 'diagnostic') ...{
          'udpStatus': 'timeout',
          'family': 'IPv4',
          'attempts': 2,
        },
      },
    ]);
  }

  @override
  Future<void> cancelProbe() async {}
}

class _LiveTestCore extends _InlineDiagnosticsTestCore
    implements LiveServerControl {
  final applied = <String?>[];
  String? active;

  @override
  Future<void> startVpn() async {
    await super.startVpn();
    active = state.settings.selected;
  }

  @override
  Future<void> stopVpn() async {
    await super.stopVpn();
    active = null;
  }

  @override
  Future<String?> activeVPNServer() async => active;

  @override
  Future<bool> switchVPNServer() async {
    applied.add(state.settings.selected);
    if (state.settings.splitDns != null || state.settings.selected != 'two') {
      return false;
    }
    active = state.settings.selected;
    return true;
  }
}

class _InlineDiagnosticsTestCore extends _DiagnosticsTestCore {
  var status = 'off';
  var starts = 0;
  var stops = 0;

  @override
  Future<String> vpnStatus() async => status;

  @override
  Future<void> startVpn() async {
    starts++;
    status = 'on';
  }

  @override
  Future<void> stopVpn() async {
    stops++;
    status = 'off';
  }

  @override
  Future<ProbeSnapshot> probeStatus() async => const ProbeSnapshot(true, [
    {'profileId': 'one', 'name': 'Первый', 'status': 'ok', 'ms': 88},
    {'profileId': 'two', 'name': 'Второй', 'status': 'ok', 'ms': 24},
  ]);
}

class _MaintenanceTestCore extends _DiagnosticsTestCore
    implements MaintenanceControl {
  int refreshes = 0;
  String? importedKind;
  final sources = <String, String>{'site': '', 'ip': ''};

  @override
  Future<ClientState> refreshDue() async {
    refreshes++;
    return state;
  }

  @override
  Future<Map<String, String>> geoSources() async => sources;

  @override
  Future<void> setGeoSource(String kind, String address) async {
    sources[kind == 'geosite' ? 'site' : 'ip'] = address;
  }

  @override
  Future<bool> importGeoFile(String kind) async {
    importedKind = kind;
    sources[kind == 'geosite' ? 'site' : 'ip'] = 'file';
    return true;
  }
}

class _TLSRejectionCore extends _TestCore {
  static const reason = 'В подписке нет серверов с проверкой подлинности TLS.';

  @override
  Future<ClientState> importSubscription(String input) async {
    throw PlatformException(code: 'subscription', message: reason);
  }

  @override
  Future<ClientState> refreshSubscription(String id) async {
    return state = ClientState.decode(
      jsonEncode({
        'subscriptions': [
          {
            'id': id,
            'title': 'Тестовая подписка',
            'canRefresh': true,
            'refreshedAt': 10,
            'attemptedAt': 20,
            'refreshFailed': true,
            'refreshIssue': reason,
            'servers': [
              {'id': 'old', 'name': 'Прежний узел', 'protocol': 'vless'},
            ],
          },
        ],
        'settings': {'selected': 'old'},
      }),
    );
  }
}

class _RefreshFailureCore extends _MaintenanceTestCore {
  @override
  Future<ClientState> refreshSubscription(String id) async {
    throw PlatformException(code: 'storage');
  }
}

class _RoutingTestCore extends _TestCore implements RoutingControl {
  final changes = <(String, String, String)>[];
  String? checkedAddress;

  @override
  Future<ClientState> changeRoutingProfile(
    String operation, {
    String id = '',
    String name = '',
  }) async {
    changes.add((operation, id, name));
    return state = ClientState(
      subscriptions: state.subscriptions,
      settings: state.settings,
      routingProfiles: const [
        RoutingProfile('default', 'Основной', 0),
        RoutingProfile('work', 'Работа', 0),
      ],
      activeRoutingProfile: operation == 'copy' ? 'work' : id,
    );
  }

  @override
  Future<CheckedRoute> checkRoute(
    String address, {
    required String ip,
    required String protocol,
    required String packageID,
  }) async {
    checkedAddress = address;
    return const CheckedRoute(
      target: 'example.org:443',
      action: RouteAction.direct,
      rule: 'Сайт без VPN',
    );
  }
}

Future<_TestCore> _openApp(WidgetTester tester, {_TestCore? core}) async {
  tester.view.physicalSize = const Size(390, 844);
  tester.view.devicePixelRatio = 1;
  addTearDown(tester.view.resetPhysicalSize);
  addTearDown(tester.view.resetDevicePixelRatio);
  core ??= _TestCore();
  await tester.pumpWidget(HyRouteApp(core: core));
  await tester.pumpAndSettle();
  return core;
}

Future<void> _tap(WidgetTester tester, String label) async {
  final matches = find.text(label);
  final tab = find.descendant(
    of: find.byType(NavigationBar),
    matching: matches,
  );
  await tester.tap(tab.evaluate().isEmpty ? matches : tab);
  await tester.pumpAndSettle();
}

Future<void> _importTestSubscription(WidgetTester tester) async {
  await _tap(tester, 'Подписки');
  await _submitTestSubscription(tester);
}

Future<void> _submitTestSubscription(WidgetTester tester) async {
  final add = find.byTooltip('Добавить подписку');
  if (add.evaluate().isEmpty) {
    await _tap(tester, 'Добавить подписку');
  } else {
    await tester.tap(add);
    await tester.pumpAndSettle();
  }
  await tester.enterText(
    find.byType(TextField),
    'https://example.org/subscribe',
  );
  await tester.pumpAndSettle();
  await _tap(tester, 'Импортировать');
}

void main() {
  test('keeps existing routing names, fallbacks and app conditions', () {
    final settings = ClientSettings.fromJson({
      'selected': 'server',
      'routing': {
        'defaultAction': 'tunnel',
        'defaultProfile': 'fallback',
        'defaultFallback': ['second'],
        'rules': [
          {
            'id': 'video',
            'name': 'Видео',
            'enabled': false,
            'action': 'tunnel',
            'domain': {'pattern': '.example.org'},
            'ports': [443, '8000-8100'],
            'fallback': ['fallback'],
            'apps': [
              {'pattern': 'com.example.one', 'kind': 'package'},
              {'pattern': 'com.example.two', 'kind': 'package'},
            ],
          },
        ],
      },
    });
    final routing = settings.toJson()['routing'] as Map;
    final rule = (routing['rules'] as List).single as Map;
    expect(routing['defaultProfile'], 'fallback');
    expect(routing['defaultFallback'], ['second']);
    expect(rule['id'], 'video');
    expect(rule['name'], 'Видео');
    expect(rule['enabled'], false);
    expect(rule['domains'], ['.example.org']);
    expect(rule['ports'], '443,8000-8100');
    expect(rule['fallback'], ['fallback']);
    expect(rule['apps'], hasLength(2));
  });

  testWidgets('saves a server group without a reserve', (tester) async {
    ServerGroup? saved;
    await tester.pumpWidget(
      MaterialApp(
        home: ServerGroupsPage(
          groups: const [],
          servers: const [
            Server(id: 'first', name: 'Основной', protocol: 'VLESS'),
            Server(id: 'second', name: 'Второй', protocol: 'VLESS'),
          ],
          save: (_, group) async {
            saved = group;
            return [?group];
          },
        ),
      ),
    );
    await tester.tap(find.text('Создать группу'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField), 'Моя группа');
    await tester.tap(find.text('Основной'));
    await tester.pumpAndSettle();
    expect(find.text('Порог переключения'), findsNothing);
    await tester.tap(find.text('Второй'));
    await tester.pumpAndSettle();
    final threshold = find.widgetWithText(TextField, 'Порог переключения');
    await tester.ensureVisible(threshold);
    expect(tester.widget<TextField>(threshold).controller!.text, '50');
    await tester.enterText(threshold, '9');
    await tester.pumpAndSettle();
    expect(find.text('Введите от 10 до 1000 мс.'), findsOneWidget);
    expect(
      tester
          .widget<FilledButton>(find.widgetWithText(FilledButton, 'Сохранить'))
          .onPressed,
      isNull,
    );
    await tester.enterText(threshold, '120');
    await tester.pumpAndSettle();
    await tester.ensureVisible(find.text('Сохранить'));
    await tester.tap(find.text('Сохранить'));
    await tester.pumpAndSettle();
    expect(saved?.primary, ['first', 'second']);
    expect(saved?.toJson()['toleranceMs'], 120);
    expect(saved?.reserve, isEmpty);
    expect(find.text('Моя группа'), findsOneWidget);
  });
  test('formats VPN journal timestamps with the device clock', () {
    final at = DateTime(2026, 11, 23, 1, 25, 34).millisecondsSinceEpoch;
    final result = formatVpnJournal(
      jsonEncode([
        {'at': at, 'message': 'Интерфейс VPN включён'},
      ]),
    );
    expect(result, ['23.11 01:25:34  Интерфейс VPN включён']);
  });

  testWidgets('adds and edits plain domain suffix and keyword conditions', (
    tester,
  ) async {
    final core = await _openApp(tester);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Добавить правило');
    await _tap(tester, 'Домен заканчивается на');
    final suffix = find.byKey(const ValueKey(RuleDomainCondition.suffix));
    await tester.enterText(suffix, 'ru');
    FocusManager.instance.primaryFocus?.unfocus();
    await tester.pumpAndSettle();
    await tester.ensureVisible(find.text('В домене есть'));
    await _tap(tester, 'В домене есть');
    final keyword = find.byKey(const ValueKey(RuleDomainCondition.contains));
    await tester.enterText(keyword, 'pzdcflix');
    FocusManager.instance.primaryFocus?.unfocus();
    await tester.pumpAndSettle();
    final direct = find.text('Напрямую');
    await tester.ensureVisible(direct);
    await _tap(tester, 'Напрямую');
    await _tap(tester, 'Сохранить');
    expect(jsonDecode(core.configuration!)['rules'].single, {
      'action': 'direct',
      'domains': ['.ru', 'keyword:pzdcflix'],
    });
    await _tap(tester, 'Окончание .ru, Содержит «pzdcflix»');
    expect(tester.widget<TextField>(suffix).controller!.text, '.ru');
    expect(tester.widget<TextField>(keyword).controller!.text, 'pzdcflix');
    await _tap(tester, 'Сохранить');
    expect(jsonDecode(core.configuration!)['rules'].single['domains'], [
      '.ru',
      'keyword:pzdcflix',
    ]);
  });

  testWidgets('saves and reopens the split DNS settings', (tester) async {
    final core = _DiagnosticsTestCore();
    await _openApp(tester, core: core);
    await tester.tap(find.widgetWithText(NavigationDestination, 'Правила'));
    await tester.pumpAndSettle();
    await _tap(tester, 'Настройки');
    final dns = find.text('Раздельный DNS');
    await tester.scrollUntilVisible(dns, 180);
    await tester.tap(dns);
    await tester.pumpAndSettle();
    await _tap(tester, 'Включить');
    await tester.enterText(
      find.byType(TextField).last,
      'example.org\nexample.net',
    );
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    await tester.ensureVisible(find.text('Сохранить'));
    await _tap(tester, 'Сохранить');
    expect(core.state.settings.splitDns?.domains, [
      'example.org',
      'example.net',
    ]);
    await tester.ensureVisible(dns);
    await tester.tap(dns);
    await tester.pumpAndSettle();
    expect(find.text('example.org\nexample.net'), findsOneWidget);
    await _tap(tester, 'Включить');
    await _tap(tester, 'Сохранить');
    expect(core.state.settings.splitDns, isNull);
  });
  testWidgets('opens route checking and copies a named rule profile', (
    tester,
  ) async {
    final core = _RoutingTestCore();
    await _openApp(tester, core: core);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Профили правил');
    await _tap(tester, 'Создать копию текущего');
    await tester.enterText(find.byType(TextFormField), 'Работа');
    await _tap(tester, 'Сохранить');
    expect(core.changes.single, ('copy', '', 'Работа'));
    await _tap(tester, 'Основной');
    expect(core.changes.last, ('activate', 'default', ''));
    await tester.pageBack();
    await tester.pumpAndSettle();
    await _tap(tester, 'Проверить адрес');
    await tester.enterText(find.byType(TextField), 'example.org');
    await tester.pumpAndSettle();
    await _tap(tester, 'Проверить');
    expect(core.checkedAddress, 'example.org');
    expect(find.text('Сайт без VPN'), findsOneWidget);
  });

  testWidgets('shows the safe TLS reason on import and refresh', (
    tester,
  ) async {
    final core = _TLSRejectionCore()
      ..state = const ClientState(
        settings: ClientSettings(selected: 'old'),
        subscriptions: [
          Subscription(
            id: 'work',
            title: 'Тестовая подписка',
            canRefresh: true,
            refreshedAt: 10,
            servers: [
              Server(id: 'old', name: 'Прежний узел', protocol: 'VLESS'),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await tester.tap(find.byTooltip('Обновить подписку'));
    await tester.pumpAndSettle();
    expect(
      find.text('${_TLSRejectionCore.reason} Список сохранён.'),
      findsOneWidget,
    );
    expect(core.state.subscriptions.single.refreshedAt, 10);
    expect(core.state.settings.selected, 'old');
    await _submitTestSubscription(tester);
    expect(find.text(_TLSRejectionCore.reason), findsOneWidget);
  });

  testWidgets(
    'manual refresh error waits for a newer complete update of its ID',
    (tester) async {
      const error =
          'Подписку не удалось сохранить. Проверьте хранилище устройства.';
      Subscription item(String id, int timestamp, {String? issue}) =>
          Subscription(
            id: id,
            title: id,
            canRefresh: true,
            refreshedAt: timestamp,
            attemptedAt: timestamp,
            refreshIssue: issue,
            servers: [Server(id: id, name: 'Узел $id', protocol: 'VLESS')],
          );
      final core = _RefreshFailureCore()
        ..state = ClientState(
          subscriptions: [item('first', 10), item('other', 10)],
        );
      await _openApp(tester, core: core);
      await tester.tap(find.byTooltip('Обновить подписку').first);
      await tester.pumpAndSettle();
      expect(find.text(error), findsOneWidget);
      Future<void> resume(Subscription first, int other) async {
        core.state = ClientState(subscriptions: [first, item('other', other)]);
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.resumed,
        );
        await tester.pumpAndSettle();
      }

      await resume(item('first', 10), 10);
      expect(find.text(error), findsOneWidget);
      await resume(item('first', 10), 11);
      expect(find.text(error), findsOneWidget);
      await resume(item('first', 12, issue: 'Частичное обновление'), 11);
      expect(find.text(error), findsOneWidget);
      await resume(item('first', 13), 11);
      expect(find.text(error), findsNothing);
      await tester.pumpWidget(const SizedBox.shrink());
    },
  );

  testWidgets('shows a partial refresh note only in subscription details', (
    tester,
  ) async {
    const note =
        'Серверы обновлены. Для автовыбора остались прежние настройки.';
    final core = _TestCore()
      ..state = const ClientState(
        subscriptions: [
          Subscription(
            id: 'partial',
            title: 'Моя подписка',
            canRefresh: true,
            refreshIssue: note,
            servers: [
              Server(id: 'demo', name: 'Рабочий сервер', protocol: 'VLESS'),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    expect(find.text('Моя подписка'), findsOneWidget);
    expect(find.text(note), findsNothing);
    await _tap(tester, 'Подписки');
    expect(find.text(note), findsNothing);
    await _tap(tester, 'Моя подписка');
    final message = find.text(note);
    expect(message, findsOneWidget);
    expect(
      tester.widget<Text>(message).style?.color,
      Theme.of(tester.element(message)).colorScheme.onSurfaceVariant,
    );
  });

  testWidgets('shows quota and failed refresh while retaining the server', (
    tester,
  ) async {
    final core = _TestCore()
      ..state = const ClientState(
        subscriptions: [
          Subscription(
            id: 'quota',
            title: 'Подписка с лимитом',
            canRefresh: true,
            usedBytes: 1 << 30,
            limitBytes: 10 << 30,
            refreshedAt: 1795400000,
            attemptedAt: 1795400100,
            refreshFailed: true,
            refreshIssue: 'Сервер подписки ответил HTTP 403.',
            servers: [
              Server(id: 'demo', name: 'Рабочий сервер', protocol: 'VLESS'),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await _tap(tester, 'Подписки');
    await _tap(tester, 'Подписка с лимитом');
    expect(find.text('1 ГиБ из 10 ГиБ'), findsOneWidget);
    expect(find.textContaining('HTTP 403. Список сохранён.'), findsOneWidget);
    expect(find.text('Рабочий сервер'), findsOneWidget);
  });

  testWidgets('configures a separate HTTPS source and local GeoIP file', (
    tester,
  ) async {
    final core = _MaintenanceTestCore();
    await _openApp(tester, core: core);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Настройки');
    await _tap(tester, 'Базы правил');
    await _tap(tester, 'geosite.dat ▾');
    await _tap(tester, 'Указать ссылку');
    await tester.enterText(
      find.byType(TextFormField),
      'https://example.org/geosite.dat',
    );
    await _tap(tester, 'Сохранить');
    expect(core.sources['site'], 'https://example.org/geosite.dat');
    await _tap(tester, 'geoip.dat ▾');
    await _tap(tester, 'Импортировать файл');
    expect(core.importedKind, 'geoip');
    expect(core.sources['ip'], 'file');
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('checks for updates when returning to the app', (tester) async {
    final core = _MaintenanceTestCore();
    await _openApp(tester, core: core);
    final before = core.refreshes;
    tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
    tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
    await tester.pumpAndSettle();
    expect(core.refreshes, before + 1);
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('checks a subscription, group and server on the same screen', (
    tester,
  ) async {
    final core = _DiagnosticsTestCore();
    await _openApp(tester, core: core);
    await tester.tap(find.byTooltip('Настройки VPN'));
    await tester.pumpAndSettle();
    await _tap(tester, 'Журнал VPN');
    expect(find.text('00:00:01  VPN отключён'), findsOneWidget);
    await tester.pageBack();
    await tester.pumpAndSettle();

    await _importTestSubscription(tester);
    await _tap(tester, 'Тестовая подписка');
    await _tap(tester, 'Обновить подписку');
    await _tap(tester, 'Финляндия');
    await _tap(tester, 'Проверить всю подписку');
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('subscription-server-fi')),
        matching: find.text('42 мс'),
      ),
      findsOneWidget,
    );
    expect(find.text('Задержка серверов'), findsNothing);

    await tester.tap(find.byTooltip('Проверить узлы группы'));
    await tester.pumpAndSettle();
    expect(find.text('vpn.example'), findsOneWidget);
    expect(find.text('Задержка серверов'), findsNothing);
    await tester.tap(find.byTooltip('Проверить задержку').first);
    await tester.pumpAndSettle();
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('subscription-server-nl')),
        matching: find.text('42 мс'),
      ),
      findsOneWidget,
    );
    expect(find.text('Задержка серверов'), findsNothing);
    expect(core.probes, [
      ('subscription', 'test'),
      ('profile', 'auto'),
      ('profile', 'nl'),
    ]);
    expect(core.state.settings.selected, 'fi');
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('refresh makes the auto profile selectable', (tester) async {
    await _openApp(tester);
    await _importTestSubscription(tester);
    await _tap(tester, 'Тестовая подписка');
    await _tap(tester, 'Обновить подписку');
    expect(find.text('⚡️ Автовыбор'), findsOneWidget);
    expect(find.text('VLESS · leastPing'), findsOneWidget);
    await _tap(tester, '⚡️ Автовыбор');
    await _tap(tester, 'Главная');
    final selector = find.byKey(const ValueKey('primary-profile'));
    expect(
      find.descendant(of: selector, matching: find.text('⚡️ Автовыбор')),
      findsOneWidget,
    );
    await tester.tap(selector);
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField), 'фин');
    await tester.pumpAndSettle();
    await tester.tap(
      find.descendant(
        of: find.byType(BottomSheet),
        matching: find.text('Финляндия'),
      ),
    );
    await tester.pumpAndSettle();
    expect(
      find.descendant(of: selector, matching: find.text('Финляндия')),
      findsOneWidget,
    );
  });

  testWidgets('adds a geosite category from the rule editor', (tester) async {
    final core = await _openApp(tester);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Добавить правило');
    await _tap(tester, 'Готовый список');
    await _tap(tester, 'geosite:youtube');
    await _tap(tester, 'Сохранить');
    expect(jsonDecode(core.configuration!)['rules'].single['domains'], [
      'geosite:youtube',
    ]);
  });

  testWidgets('uses the host of a pasted URL and keeps the draft on failure', (
    tester,
  ) async {
    final core = await _openApp(tester);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Добавить правило');
    final input = find.byType(TextField).first;
    await tester.enterText(input, 'https://example.org/page?token=test');
    await tester.pumpAndSettle();
    expect(find.text('В правило попадёт: example.org'), findsOneWidget);
    await _tap(tester, 'Напрямую');
    core.rejectSave = true;
    await _tap(tester, 'Сохранить');
    expect(
      tester.widget<TextField>(input).controller!.text,
      'https://example.org/page?token=test',
    );
    expect(find.textContaining('Проверьте сайт'), findsOneWidget);
    expect(find.textContaining('Проверьте сайт').hitTestable(), findsOneWidget);
    core.rejectSave = false;
    await _tap(tester, 'Сохранить');
    expect(jsonDecode(core.configuration!)['rules'].single, {
      'action': 'direct',
      'domains': ['example.org'],
    });
  });

  testWidgets('adds an Android rule by app name', (tester) async {
    final core = await _openApp(tester);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Добавить правило');
    await _tap(tester, 'Приложение');
    await _tap(tester, 'Тестовый браузер');
    await _tap(tester, 'Сохранить');
    expect(find.text('Тестовый браузер'), findsOneWidget);
    expect(jsonDecode(core.configuration!)['rules'].single['apps'], [
      {'kind': 'package', 'pattern': 'org.example.app'},
    ]);
  });

  testWidgets(
    'reads the clipboard only after permission on the import screen',
    (tester) async {
      var metadataChecks = 0;
      var reads = 0;
      const url = 'https://example.org/test-subscription';
      final messenger =
          TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
      messenger.setMockMethodCallHandler(SystemChannels.platform, (call) async {
        if (call.method == 'Clipboard.hasStrings') {
          metadataChecks++;
          return {'value': true};
        }
        if (call.method == 'Clipboard.getData') {
          reads++;
          return {'text': '  $url\n'};
        }
        return null;
      });
      addTearDown(
        () => messenger.setMockMethodCallHandler(SystemChannels.platform, null),
      );
      final core = await _openApp(tester);
      expect(metadataChecks, 0);
      await _tap(tester, 'Подписки');
      await _tap(tester, 'Добавить подписку');
      expect(find.text('Разрешить вставку?'), findsOneWidget);
      expect(reads, 0);
      await _tap(tester, 'Не сейчас');
      expect(reads, 0);
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller!.text,
        isEmpty,
      );
      await tester.binding.handlePopRoute();
      await tester.pumpAndSettle();
      await _tap(tester, 'Добавить подписку');
      await _tap(tester, 'Разрешить');
      expect(reads, 1);
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller!.text,
        url,
      );
      expect(core.input, isNull);
      await _tap(tester, 'Импортировать');
      expect(core.input, url);
    },
  );

  testWidgets('imports after the subscription tab saves its scroll offset', (
    tester,
  ) async {
    await _openApp(tester);
    await _tap(tester, 'Подписки');
    final scrollable = tester.state<ScrollableState>(find.byType(Scrollable));
    scrollable.position.jumpTo(1);
    await tester.pumpAndSettle();
    await _submitTestSubscription(tester);
    expect(tester.takeException(), isNull);
    await _tap(tester, 'Тестовая подписка');
    expect(find.text('Нидерланды'), findsOneWidget);
    await _tap(tester, 'Главная');
    await _tap(tester, 'Подписки');
    expect(tester.takeException(), isNull);
    expect(find.text('Нидерланды'), findsOneWidget);
  });

  testWidgets('imports a subscription and selects its first profile', (
    tester,
  ) async {
    final core = await _openApp(tester);
    expect(find.text('VPN выключен'), findsOneWidget);
    await _importTestSubscription(tester);
    expect(core.input, 'https://example.org/subscribe');
    expect(find.text('Тестовая подписка'), findsOneWidget);
    await _tap(tester, 'Главная');
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('primary-profile')),
        matching: find.text('Нидерланды'),
      ),
      findsOneWidget,
    );
  });

  testWidgets(
    'submits a destination rule using the native configuration schema',
    (tester) async {
      final core = await _openApp(tester);
      await _tap(tester, 'Правила');
      await _tap(tester, 'Добавить правило');
      await tester.enterText(find.byType(TextField).first, '.example.org');
      await _tap(tester, 'Сохранить');
      expect(find.text('Окончание .example.org'), findsOneWidget);
      expect(jsonDecode(core.configuration!), {
        'defaultAction': 'tunnel',
        'rules': [
          {
            'action': 'tunnel',
            'domains': ['.example.org'],
          },
        ],
        'viaProfiles': <String, String>{},
      });
    },
  );

  testWidgets('finds Gecko and makes the exit primary with its VLESS entry', (
    tester,
  ) async {
    final core = _TestCore()
      ..state = const ClientState(
        settings: ClientSettings(selected: 'bridge'),
        subscriptions: [
          Subscription(
            id: 'test',
            title: 'Серверы VPN',
            servers: [
              Server(
                id: 'bridge',
                name: 'Мост',
                protocol: 'VLESS',
                transportLabel: 'VLESS / REALITY / TCP',
              ),
              Server(
                id: 'exit',
                name: 'Швеция',
                protocol: 'Hysteria 2',
                transportLabel: 'HYSTERIA2 / GECKO / UDP',
              ),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Настройки');
    await _tap(tester, 'Цепочки профилей');
    await _tap(tester, 'Выходной профиль');
    await tester.enterText(find.byType(TextField), 'gecko');
    await tester.pumpAndSettle();
    expect(find.text('Мост'), findsNothing);
    await _tap(tester, 'Швеция');
    await _tap(tester, 'Подключать через');
    expect(find.text('Швеция'), findsNothing);
    await _tap(tester, 'Мост');
    expect(find.textContaining('пропускать UDP'), findsOneWidget);
    await _tap(tester, 'Сделать выходной профиль основным');
    await _tap(tester, 'Сохранить');
    expect(core.state.settings.selected, 'exit');
    expect(core.state.settings.via, {'exit': 'bridge'});
    await _tap(tester, 'Главная');
    final primary = find.byKey(const ValueKey('primary-profile'));
    for (final label in ['Швеция', 'Через Мост', 'HYSTERIA2 / GECKO / UDP']) {
      expect(
        find.descendant(of: primary, matching: find.text(label)),
        findsOneWidget,
      );
    }
  });

  testWidgets('sets a profile chain and Android app scope', (tester) async {
    final core = await _openApp(tester);
    await _importTestSubscription(tester);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Настройки');
    await _tap(tester, 'Цепочки профилей');
    await tester.tap(find.byKey(const ValueKey('chain-exit')));
    await tester.pumpAndSettle();
    await _tap(tester, 'Нидерланды');
    await _tap(tester, 'Подключать через');
    await _tap(tester, 'Финляндия');
    await _tap(tester, 'Сохранить');
    expect(find.text('Нидерланды через Финляндия'), findsOneWidget);
    expect(jsonDecode(core.configuration!)['viaProfiles'], {'nl': 'fi'});

    await _tap(tester, 'Приложения в VPN');
    await tester.tap(
      find.descendant(
        of: find.byType(AlertDialog),
        matching: find.text('Все приложения'),
      ),
    );
    await tester.pumpAndSettle();
    await _tap(tester, 'Только выбранные');
    await _tap(tester, 'Выбрать приложения');
    await _tap(tester, 'Тестовый браузер');
    await _tap(tester, 'Готово (1)');
    await _tap(tester, 'Сохранить');
    expect(find.text('Только выбранные'), findsOneWidget);

    await _tap(tester, 'Подписки');
    await _tap(tester, 'Тестовая подписка');
    await _tap(tester, 'Финляндия');
    await tester.pumpWidget(const SizedBox.shrink());
    await tester.pumpWidget(HyRouteApp(core: core));
    await tester.pumpAndSettle();
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('primary-profile')),
        matching: find.text('Финляндия'),
      ),
      findsOneWidget,
    );
    await _tap(tester, 'Подписки');
    expect(find.text('Тестовая подписка'), findsOneWidget);
    await _tap(tester, 'Правила');
    await _tap(tester, 'Настройки');
    expect(find.text('Только выбранные'), findsOneWidget);
    expect(find.text('Нидерланды через Финляндия'), findsOneWidget);
  });

  testWidgets(
    'measures and sorts servers on home with a pinned connect button',
    (tester) async {
      final core = _InlineDiagnosticsTestCore()
        ..state = ClientState(
          subscriptions: [
            Subscription(
              id: 'latency-list',
              title: 'Рабочие серверы',
              servers: [
                const Server(id: 'one', name: 'Первый', protocol: 'VLESS'),
                const Server(id: 'two', name: 'Второй', protocol: 'Hysteria 2'),
                for (var index = 0; index < 12; index++)
                  Server(
                    id: 'extra-$index',
                    name: 'Ещё $index',
                    protocol: 'VLESS',
                  ),
              ],
            ),
          ],
        );
      await _openApp(tester, core: core);
      tester.view.physicalSize = const Size(320, 650);
      tester.platformDispatcher.textScaleFactorTestValue = 1.5;
      addTearDown(tester.platformDispatcher.clearTextScaleFactorTestValue);
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(const ValueKey('home-probe-latency-list')));
      await tester.pumpAndSettle();
      expect(core.probes, [('subscription', 'latency-list')]);
      expect(find.text('Задержка серверов'), findsNothing);
      expect(find.textContaining('24 мс'), findsOneWidget);
      final first = find.byKey(const ValueKey('home-server-one'));
      final second = find.byKey(const ValueKey('home-server-two'));
      expect(
        tester.getTopLeft(first).dy,
        lessThan(tester.getTopLeft(second).dy),
      );
      await tester.ensureVisible(find.byTooltip('Сначала быстрые'));
      await tester.pumpAndSettle();
      await tester.tap(find.byTooltip('Сначала быстрые'));
      await tester.pumpAndSettle();
      expect(
        tester.getTopLeft(second).dy,
        lessThan(tester.getTopLeft(first).dy),
      );

      final button = find.byKey(const ValueKey('sticky-connect'));
      final buttonPosition = tester.getTopLeft(button);
      await tester.drag(find.byType(ListView).first, const Offset(0, -350));
      await tester.pumpAndSettle();
      expect(tester.getTopLeft(button), buttonPosition);
      expect(button.hitTestable(), findsOneWidget);
      expect(tester.takeException(), isNull);
      await tester.pumpWidget(const SizedBox.shrink());
    },
  );

  testWidgets(
    'shows Gecko, flag and separate details without changing selection',
    (tester) async {
      final server = Server.fromJson({
        'id': 'nl',
        'name': '🇳🇱 Нидерланды | Тест',
        'host': 'nl.example.test',
        'transportLabel': 'HYSTERIA2 / GECKO / UDP',
      });
      final core = _DiagnosticsTestCore()
        ..state = ClientState(
          subscriptions: [
            Subscription(
              id: 'test',
              title: 'Рабочие',
              servers: [
                const Server(id: 'fi', name: 'Финляндия', protocol: 'VLESS'),
                server,
              ],
            ),
          ],
          settings: const ClientSettings(selected: 'fi'),
        );
      await _openApp(tester, core: core);
      expect(find.text('🇳🇱'), findsOneWidget);
      expect(find.text('Нидерланды | Тест'), findsOneWidget);
      expect(find.text('HYSTERIA2 / GECKO / UDP'), findsOneWidget);
      await tester.tap(find.byTooltip('Сведения о сервере').last);
      await tester.pumpAndSettle();
      expect(find.text('nl.example.test'), findsOneWidget);
      await _tap(tester, 'Проверить задержку');
      expect(core.probes, [('profile', 'nl')]);
      expect(core.state.settings.selected, 'fi');
      expect(find.text('42 мс'), findsOneWidget);
      await tester.tap(find.byTooltip('Сведения о сервере').last);
      await tester.pumpAndSettle();
      await _tap(tester, 'Проверить HTTPS и UDP');
      expect(core.probes.last, ('diagnostic', 'nl'));
      expect(find.text('HTTPS · 42 мс'), findsOneWidget);
      expect(find.text('UDP · DNS · Нет ответа'), findsOneWidget);
      expect(find.text('IPv4 · вторая попытка'), findsOneWidget);
      expect(core.state.settings.selected, 'fi');
      Navigator.of(tester.element(find.text('Проверить HTTPS и UDP'))).pop();
      await tester.pumpAndSettle();
      await _tap(tester, 'Подписки');
      await tester.enterText(
        find.byKey(const ValueKey('subscription-search')),
        'gecko',
      );
      await tester.pumpAndSettle();
      expect(find.text('Нидерланды | Тест'), findsOneWidget);
      expect(find.text('Финляндия'), findsNothing);
      await tester.pumpWidget(const SizedBox.shrink());
    },
  );

  testWidgets('finds matching profiles across subscriptions', (tester) async {
    final core = _InlineDiagnosticsTestCore()
      ..state = const ClientState(
        subscriptions: [
          Subscription(
            id: 'mixed',
            title: 'Рабочие',
            servers: [
              Server(id: 'finland', name: 'Финляндия', protocol: 'VLESS'),
              Server(id: 'japan', name: 'Япония', protocol: 'Hysteria 2'),
            ],
          ),
          Subscription(
            id: 'separate',
            title: 'Резерв',
            servers: [Server(id: 'poland', name: 'Польша', protocol: 'VLESS')],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await _tap(tester, 'Подписки');
    final search = find.byKey(const ValueKey('subscription-search'));
    await tester.enterText(search, 'фИн');
    await tester.pumpAndSettle();
    expect(find.text('Финляндия'), findsOneWidget);
    expect(find.text('Япония'), findsNothing);
    expect(find.text('Резерв'), findsNothing);
    await tester.enterText(search, 'нет такого');
    await tester.pumpAndSettle();
    expect(find.text('Серверы и подписки не найдены.'), findsOneWidget);
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets(
    'keeps an invalid import visible above the keyboard on compact screens',
    (tester) async {
      await _openApp(tester, core: _TestCore()..failImport = true);
      tester.view.physicalSize = const Size(320, 650);
      tester.platformDispatcher.textScaleFactorTestValue = 1.5;
      addTearDown(tester.platformDispatcher.clearTextScaleFactorTestValue);
      addTearDown(tester.view.resetViewInsets);

      await _tap(tester, 'Добавить подписку');
      final input = find.byType(TextField);
      await tester.enterText(input, 'invalid-subscription');
      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      await tester.pumpAndSettle();
      await _tap(tester, 'Импортировать');

      expect(
        tester.widget<TextField>(input).controller!.text,
        'invalid-subscription',
      );
      expect(find.text('Импортировать').hitTestable(), findsOneWidget);
      expect(
        find.textContaining('Импорт не удался').hitTestable(),
        findsOneWidget,
      );
      expect(tester.takeException(), isNull);
    },
  );

  for (final split in [true, false]) {
    testWidgets('live selection survives Home remount (split DNS $split)', (
      tester,
    ) async {
      final core = _LiveTestCore()
        ..state = ClientState(
          settings: ClientSettings(
            selected: 'one',
            splitDns: split
                ? const SplitDns('1.1.1.1', '8.8.8.8', ['example.org'])
                : null,
          ),
          subscriptions: const [
            Subscription(
              id: 'work',
              servers: [
                Server(id: 'one', name: 'Первый', protocol: 'VLESS'),
                Server(id: 'two', name: 'Второй', protocol: 'Hysteria 2'),
              ],
            ),
          ],
        );
      final apply = find.text('Применить настройки');
      await _openApp(tester, core: core);
      await _tap(tester, 'Подключить VPN');
      await tester.tap(find.byKey(const ValueKey('home-server-two')));
      await tester.pumpAndSettle();
      expect(core.state.settings.selected, 'two');
      expect(core.active, split ? 'one' : 'two');
      expect(apply, split ? findsOneWidget : findsNothing);
      await tester.pumpWidget(const SizedBox.shrink());
      await _openApp(tester, core: core);
      expect(core.starts, 1);
      expect(core.stops, 0);
      expect(core.applied, ['two']);
      expect(apply, split ? findsOneWidget : findsNothing);
      await _tap(tester, 'Отключить VPN');
      await _tap(tester, 'Подключить VPN');
      expect(core.active, 'two');
      expect(apply, findsNothing);
      await tester.pumpWidget(const SizedBox.shrink());
    });
  }

  testWidgets('keeps the VPN up and offers reconnect only on refusal', (
    tester,
  ) async {
    final core = _LiveTestCore()
      ..state = const ClientState(
        settings: ClientSettings(selected: 'one'),
        subscriptions: [
          Subscription(
            id: 'work',
            title: 'Рабочая подписка',
            servers: [
              Server(id: 'one', name: 'Первый', protocol: 'VLESS'),
              Server(id: 'two', name: 'Второй', protocol: 'Hysteria 2'),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await _tap(tester, 'Подключить VPN');
    await tester.tap(find.byKey(const ValueKey('home-server-two')));
    await tester.pumpAndSettle();
    expect(core.applied, ['two']);
    expect(find.text('Применить настройки'), findsNothing);
    await tester.tap(find.byKey(const ValueKey('home-server-one')));
    await tester.pumpAndSettle();
    expect(core.applied, ['two', 'one']);
    expect(find.text('Применить настройки'), findsOneWidget);
    expect(core.stops, 0);
    expect(core.starts, 1);
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('switches server and applies it with one reconnect action', (
    tester,
  ) async {
    final core = _InlineDiagnosticsTestCore()
      ..state = const ClientState(
        subscriptions: [
          Subscription(
            id: 'work',
            title: 'Рабочая подписка',
            servers: [
              Server(id: 'one', name: 'Первый', protocol: 'VLESS'),
              Server(id: 'two', name: 'Второй', protocol: 'Hysteria 2'),
            ],
          ),
        ],
      );
    await _openApp(tester, core: core);
    await _tap(tester, 'Подключить VPN');
    await tester.tap(find.byKey(const ValueKey('home-server-two')));
    await tester.pumpAndSettle();
    expect(core.state.settings.selected, 'two');
    await _tap(tester, 'Применить настройки');
    expect(core.stops, 1);
    expect(core.starts, 2);
    expect(find.text('Применить настройки'), findsNothing);
    await tester.pumpWidget(const SizedBox.shrink());
  });
}
