import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import 'core.dart';

Future<void> pollProbe(
  DiagnosticsControl core,
  String scope,
  String id, {
  required bool Function() active,
  required void Function(ProbeSnapshot) report,
}) async {
  var snapshot = await core.startProbe(scope, id);
  while (active()) {
    report(snapshot);
    if (snapshot.done) return;
    await Future<void>.delayed(const Duration(milliseconds: 400));
    if (!active()) return;
    snapshot = await core.probeStatus();
  }
}

String? probeUDPLabel(Map<String, dynamic> row) => switch (row['udpStatus']) {
  'ok' => "${row['udpMs']} мс",
  'dns_error' => 'Есть ответ, ошибка DNS',
  'timeout' => 'Нет ответа',
  'skipped' => 'Проверка пропущена',
  null => null,
  _ => 'Ошибка передачи',
};

String probeRowLabel(Map<String, dynamic> row) => switch (row['status']) {
  'ok' => '${row['ms']} мс',
  'running' => 'Проверка…',
  'pending' => 'В очереди',
  'timeout' => 'Тайм-аут',
  'quic_timeout' => 'QUIC не ответил',
  'chain_inactive' => 'Цепочка не активна. Примените настройки VPN',
  'unreachable' => 'Сеть недоступна',
  'denied' => 'Доступ к сети запрещён',
  'mtu' => 'Пакет больше MTU',
  'certificate' => 'Ошибка сертификата',
  'auth' => 'Сервер отклонил вход',
  'tls' => 'Ошибка TLS',
  'dns' => 'Ошибка DNS',
  'configuration' => 'Ошибка профиля',
  'response' => 'Ответ не 204',
  'cancelled' => 'Отменено',
  _ => 'Нет соединения',
};

class VPNJournalPage extends StatefulWidget {
  const VPNJournalPage({super.key, required this.core});

  final DiagnosticsControl core;

  @override
  State<VPNJournalPage> createState() => _VPNJournalPageState();
}

class _VPNJournalPageState extends State<VPNJournalPage> {
  List<String> _lines = const [];
  bool _loading = true;
  bool _failed = false;

  @override
  void initState() {
    super.initState();
    unawaited(_load());
  }

  Future<void> _load() async {
    try {
      final lines = await widget.core.vpnJournal();
      if (mounted) {
        setState(() {
          _lines = lines;
          _failed = false;
        });
      }
    } on Exception {
      if (mounted) setState(() => _failed = true);
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  @override
  Widget build(BuildContext context) => Scaffold(
    appBar: AppBar(
      title: const Text('Журнал VPN'),
      actions: [
        IconButton(
          icon: const Icon(Icons.refresh),
          tooltip: 'Обновить',
          onPressed: _load,
        ),
        IconButton(
          icon: const Icon(Icons.copy),
          tooltip: 'Копировать журнал',
          onPressed: _lines.isEmpty
              ? null
              : () => Clipboard.setData(ClipboardData(text: _lines.join('\n'))),
        ),
      ],
    ),
    body: _loading
        ? const Center(child: CircularProgressIndicator())
        : _failed || _lines.isEmpty
        ? Center(
            child: Text(
              _failed ? 'Не удалось прочитать журнал' : 'Событий пока нет',
            ),
          )
        : RefreshIndicator(
            onRefresh: _load,
            child: ListView.separated(
              physics: const AlwaysScrollableScrollPhysics(),
              padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 12),
              itemCount: _lines.length,
              separatorBuilder: (_, _) => const Divider(height: 20),
              itemBuilder: (_, index) => SelectableText(_lines[index]),
            ),
          ),
  );
}
