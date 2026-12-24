import 'package:flutter/material.dart';

import 'core.dart';

class ServerRow extends StatelessWidget {
  const ServerRow({
    super.key,
    required this.server,
    required this.selected,
    required this.onTap,
    this.latency,
    this.status,
    this.action,
  });

  final Server server;
  final bool selected;
  final VoidCallback? onTap;
  final int? latency;
  final String? status;
  final Widget? action;

  static final _flag = RegExp(r'[\u{1F1E6}-\u{1F1FF}]{2}', unicode: true);

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colors = theme.colorScheme;
    final flag = _flag.firstMatch(server.name)?.group(0);
    final title = flag == null
        ? server.name
        : server.name.replaceFirst(flag, '').trim();
    final large = MediaQuery.textScalerOf(context).scale(16) > 21;
    final delay = latency == null
        ? null
        : Text(
            '$latency мс',
            style: theme.textTheme.labelMedium?.copyWith(
              fontFeatures: const [FontFeature.tabularFigures()],
              color: theme.brightness == Brightness.dark
                  ? const Color(0xff83d5ac)
                  : const Color(0xff24724f),
            ),
          );
    return Row(
      children: [
        Expanded(
          child: Semantics(
            selected: selected,
            button: true,
            child: InkWell(
              onTap: onTap,
              child: Container(
                constraints: const BoxConstraints(minHeight: 48),
                padding: const EdgeInsets.symmetric(vertical: 4),
                child: Row(
                  children: [
                    const SizedBox(width: 8),
                    SizedBox.square(
                      dimension: 8,
                      child: selected
                          ? const DecoratedBox(
                              decoration: BoxDecoration(
                                color: Color(0xffff9800),
                                shape: BoxShape.circle,
                              ),
                            )
                          : null,
                    ),
                    const SizedBox(width: 4),
                    SizedBox.square(
                      dimension: 26,
                      child: flag == null
                          ? Icon(
                              server.balance
                                  ? Icons.layers_outlined
                                  : Icons.public,
                              size: 22,
                              color: colors.primary,
                            )
                          : ClipOval(
                              child: OverflowBox(
                                maxWidth: 48,
                                maxHeight: 48,
                                child: Text(
                                  flag,
                                  textScaler: TextScaler.noScaling,
                                  style: const TextStyle(
                                    fontSize: 34,
                                    height: 1,
                                  ),
                                ),
                              ),
                            ),
                    ),
                    const SizedBox(width: 9),
                    Expanded(
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            title.isEmpty ? server.name : title,
                            maxLines: large ? null : 1,
                            overflow: large ? null : TextOverflow.ellipsis,
                            style: theme.textTheme.bodyLarge?.copyWith(
                              height: 1.3,
                              fontWeight: selected
                                  ? FontWeight.w500
                                  : FontWeight.normal,
                              color: server.missing
                                  ? colors.onSurfaceVariant
                                  : colors.onSurface,
                            ),
                          ),
                          Text(
                            server.missing
                                ? 'Сервер недоступен'
                                : server.serverLabel,
                            style: theme.textTheme.labelSmall?.copyWith(
                              color: colors.onSurfaceVariant,
                              fontWeight: FontWeight.normal,
                              letterSpacing: 0.2,
                            ),
                          ),
                          if (status != null)
                            Text(status!, style: theme.textTheme.bodySmall),
                          if (large && delay != null) delay,
                        ],
                      ),
                    ),
                    if (!large && delay != null) ...[
                      const SizedBox(width: 5),
                      delay,
                    ],
                    if (action == null) const SizedBox(width: 12),
                  ],
                ),
              ),
            ),
          ),
        ),
        ?action,
      ],
    );
  }
}
