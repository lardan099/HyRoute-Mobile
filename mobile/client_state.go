package mobile

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"
)

type savedSubscription struct {
	ID            string               `json:"id"`
	URL           string               `json:"url,omitempty"`
	Snapshot      importedSubscription `json:"snapshot"`
	RefreshedAt   int64                `json:"refreshedAt,omitempty"`
	AttemptedAt   int64                `json:"attemptedAt,omitempty"`
	RefreshFailed bool                 `json:"refreshFailed,omitempty"`
	RefreshIssue  string               `json:"refreshIssue,omitempty"`
}

type clientSettings struct {
	Selected    string            `json:"selected,omitempty"`
	Routing     json.RawMessage   `json:"routing,omitempty"`
	AppScope    string            `json:"appScope,omitempty"`
	AppPackages []string          `json:"appPackages,omitempty"`
	SplitDNS    *splitDNSSettings `json:"splitDNS,omitempty"`
}

type clientState struct {
	Subscriptions        []savedSubscription `json:"subscriptions,omitempty"`
	Settings             clientSettings      `json:"settings"`
	ActiveRoutingProfile string              `json:"activeRoutingProfile,omitempty"`
	RoutingProfiles      []routingProfile    `json:"routingProfiles,omitempty"`
	ServerGroups         []serverGroup       `json:"serverGroups,omitempty"`
}

func decodeClientState(raw string) (clientState, error) {
	var state clientState
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			return state, errors.New("хранилище приложения повреждено")
		}
	}
	return state, nil
}

// VPNRecoveryState keeps only the settings and server data needed to start a tunnel.
func VPNRecoveryState(raw string) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(state.recovery())
	return string(data), err
}

func (state clientState) recovery() clientState {
	recovery := clientState{Settings: state.Settings, ServerGroups: state.ServerGroups}
	for _, item := range state.Subscriptions {
		recovery.Subscriptions = append(recovery.Subscriptions, savedSubscription{
			Snapshot: importedSubscription{Servers: item.Snapshot.Servers},
		})
	}
	return recovery
}

// AddClientSubscription returns an updated snapshot for encrypted storage only.
func AddClientSubscription(raw, input string, fromURL bool) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	if fromURL {
		input = strings.TrimSpace(input)
		for index, item := range state.Subscriptions {
			if item.URL == input {
				return refreshClientSubscription(state, index)
			}
		}
	}
	imported, err := importInput(input, fromURL)
	if err != nil {
		return "", err
	}
	item := savedSubscription{ID: rand.Text()}
	if err := json.Unmarshal([]byte(imported), &item.Snapshot); err != nil {
		return "", err
	}
	if fromURL {
		item.URL = input
		item.RefreshedAt = time.Now().Unix()
	}
	state.Subscriptions = append(state.Subscriptions, item)
	if state.Settings.Selected == "" {
		for _, server := range item.Snapshot.Servers {
			if server.Missing {
				continue
			}
			if state.Settings.Selected == "" || server.Balance != nil {
				state.Settings.Selected = server.ID
			}
			if server.Balance != nil {
				break
			}
		}
	}
	data, err := json.Marshal(state)
	return string(data), err
}

// RefreshClientSubscription updates the saved URL snapshot while preserving
// IDs referenced by local rules, chains and the selected profile.
func RefreshClientSubscription(raw, subscriptionID string) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	for index, item := range state.Subscriptions {
		if item.ID == subscriptionID && item.URL != "" {
			return refreshClientSubscription(state, index)
		}
	}
	return "", errors.New("ссылка подписки недоступна")
}

func refreshClientSubscription(state clientState, index int) (string, error) {
	fresh, err := FetchSubscription(state.Subscriptions[index].URL)
	if err != nil {
		return "", err
	}
	return mergeClientSubscription(state, index, fresh)
}

// AttemptClientSubscriptionRefresh persists the status of a manual attempt,
// keeping the last working server list if the request fails.
func AttemptClientSubscriptionRefresh(raw, subscriptionID string) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	for index, item := range state.Subscriptions {
		if item.ID == subscriptionID && item.URL != "" {
			return attemptClientSubscriptionRefresh(state, index, time.Now(), FetchSubscription)
		}
	}
	return "", errors.New("ссылка подписки недоступна")
}

func attemptClientSubscriptionRefresh(state clientState, index int, now time.Time, fetch func(string) (string, error)) (string, error) {
	item := &state.Subscriptions[index]
	item.AttemptedAt = now.Unix()
	fresh, err := fetch(item.URL)
	if err != nil {
		item.RefreshFailed = true
		item.RefreshIssue = SubscriptionImportMessage(err.Error())
	} else if err := applyRefreshedSubscription(&state, index, fresh, now); err != nil {
		return "", err
	}
	data, err := json.Marshal(state)
	return string(data), err
}

// AutoRefreshSubscriptions updates due URL subscriptions in the encrypted snapshot.
func AutoRefreshSubscriptions(raw string) (string, error) {
	return refreshDueSubscriptions(context.Background(), raw)
}

func autoRefreshSubscriptions(ctx context.Context, raw string, now time.Time, fetch func(context.Context, string) (string, error)) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	changed := false
	for index := range state.Subscriptions {
		item := &state.Subscriptions[index]
		if item.URL == "" || (item.RefreshIssue == "" && now.Sub(time.Unix(item.RefreshedAt, 0)) < 24*time.Hour) ||
			now.Sub(time.Unix(item.AttemptedAt, 0)) < time.Hour || ctx.Err() != nil {
			continue
		}
		fresh, err := fetch(ctx, item.URL)
		// Expiring the OS background task does not tell us anything about
		// the subscription. Keep completed updates and retry this one later.
		if err != nil && ctx.Err() != nil {
			break
		}
		changed = true
		item.AttemptedAt = now.Unix()
		if err != nil {
			item.RefreshFailed = true
			item.RefreshIssue = SubscriptionImportMessage(err.Error())
			continue
		}
		if err := applyRefreshedSubscription(&state, index, fresh, now); err != nil {
			return "", err
		}
	}
	if !changed {
		return raw, nil
	}
	data, err := json.Marshal(state)
	return string(data), err
}

func mergeClientSubscription(state clientState, index int, fresh string) (string, error) {
	if err := applyRefreshedSubscription(&state, index, fresh, time.Now()); err != nil {
		return "", err
	}
	data, err := json.Marshal(state)
	return string(data), err
}

func applyRefreshedSubscription(state *clientState, index int, fresh string, now time.Time) error {
	item := &state.Subscriptions[index]
	references, err := state.routingReferences()
	if err != nil {
		return err
	}
	for _, group := range state.ServerGroups {
		references = append(references, group.memberIDs()...)
	}
	var next importedSubscription
	if err := json.Unmarshal([]byte(fresh), &next); err != nil || len(next.Servers) == 0 {
		return errors.New("в новой подписке нет серверов")
	}
	item.AttemptedAt = now.Unix()
	partial, usable := next.retainBalances(item.Snapshot)
	if !usable {
		item.RefreshFailed = true
		item.RefreshIssue = "Провайдер не прислал настройки автовыбора."
		return nil
	}
	next.mergeServers(item.Snapshot, references)
	item.Snapshot = next
	item.RefreshedAt = now.Unix()
	item.RefreshFailed = false
	item.RefreshIssue = ""
	if partial {
		item.RefreshIssue = "Серверы обновлены. Для автовыбора остались прежние настройки."
	}
	return nil
}

func (state clientState) routingReferences() ([]string, error) {
	refs, err := appendRoutingReferences([]string{state.Settings.Selected}, state.Settings.Routing)
	if err != nil {
		return nil, err
	}
	for _, profile := range state.RoutingProfiles {
		if profile.ID != state.activeRoutingID() {
			refs, err = appendRoutingReferences(refs, profile.Routing)
			if err != nil {
				return nil, err
			}
		}
	}
	return refs, nil
}

func appendRoutingReferences(references []string, raw json.RawMessage) ([]string, error) {
	var cfg routingConfig
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
	}
	references = append(references, cfg.DefaultProfile)
	references = append(references, cfg.DefaultFallback...)
	for _, rule := range cfg.Rules {
		references = append(references, rule.Profile)
		references = append(references, rule.Fallback...)
	}
	for exit, entry := range cfg.ViaProfiles {
		references = append(references, exit, entry)
	}
	return references, nil
}

// SaveClientSettings validates the routing settings before replacing them.
func SaveClientSettings(raw, settingsJSON string, android bool) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	var settings clientSettings
	if err := json.Unmarshal([]byte(settingsJSON), &settings); err != nil {
		return "", err
	}
	if err := settings.SplitDNS.normalize(); err != nil {
		return "", err
	}
	var cfg routingConfig
	if len(settings.Routing) != 0 {
		if err := json.Unmarshal(settings.Routing, &cfg); err != nil {
			return "", err
		}
		if err := state.validateGroupChains(cfg.ViaProfiles); err != nil {
			return "", err
		}
	}
	if _, err := newRouter(string(settings.Routing), settings.Selected, android); err != nil {
		var pending *unavailableGeoError
		if android || !errors.As(err, &pending) ||
			(!sameRuleConfig(state.Settings.Routing, settings.Routing) && !geoRepairProgress(state.Settings, pending)) {
			return "", err
		}
	}
	state.Settings = settings
	data, err := json.Marshal(state)
	return string(data), err
}

// Keep a partial repair when it removes missing destinations without adding any.
func geoRepairProgress(previous clientSettings, pending *unavailableGeoError) bool {
	_, err := newRouter(string(previous.Routing), previous.Selected, false)
	var old *unavailableGeoError
	if !errors.As(err, &old) || len(pending.categories) >= len(old.categories) {
		return false
	}
	count := make(map[string]int)
	for _, category := range old.categories {
		count[category]++
	}
	for _, category := range pending.categories {
		count[category]--
		if count[category] < 0 {
			return false
		}
	}
	return true
}

// A user can repair a profile chain or selection while an existing GeoIP or
// GeoSite category is unavailable. Starting the VPN still validates all rules.
func sameRuleConfig(previous, next json.RawMessage) bool {
	var oldConfig, newConfig routingConfig
	return json.Unmarshal(previous, &oldConfig) == nil && json.Unmarshal(next, &newConfig) == nil &&
		reflect.DeepEqual(oldConfig.Config, newConfig.Config)
}

// ClientStateView strips subscription links and connection credentials from the
// saved state before exposing it to the application UI.
func ClientStateView(raw string) (string, error) {
	state, err := decodeClientState(raw)
	if err != nil {
		return "", err
	}
	view := struct {
		Subscriptions        []subscriptionPreview `json:"subscriptions"`
		Settings             clientSettings        `json:"settings"`
		ActiveRoutingProfile string                `json:"activeRoutingProfile"`
		RoutingProfiles      []routingProfileView  `json:"routingProfiles"`
		ServerGroups         []serverGroup         `json:"serverGroups,omitempty"`
		GroupServers         []serverPreview       `json:"groupServers,omitempty"`
	}{
		Subscriptions:        make([]subscriptionPreview, 0, len(state.Subscriptions)),
		Settings:             state.Settings,
		ActiveRoutingProfile: state.activeRoutingID(),
		RoutingProfiles:      state.routingProfileViews(),
		ServerGroups:         state.ServerGroups,
	}
	for _, item := range state.Subscriptions {
		preview := previewSubscription(item.ID, item.Snapshot)
		preview.CanRefresh = item.URL != ""
		preview.RefreshedAt = item.RefreshedAt
		preview.AttemptedAt = item.AttemptedAt
		preview.RefreshFailed = item.RefreshFailed || item.AttemptedAt > item.RefreshedAt
		preview.RefreshIssue = item.RefreshIssue
		view.Subscriptions = append(view.Subscriptions, preview)
	}
	servers, order := state.groupCandidates()
	for _, id := range order {
		profile := servers[id].profile
		view.GroupServers = append(view.GroupServers, serverPreview{
			ID: id, Name: profile.Name, Host: profile.Host, Protocol: profile.Protocol,
		})
	}
	if len(state.ServerGroups) > 0 {
		preview := subscriptionPreview{ID: groupSubscriptionID, Title: "Мои группы"}
		for _, group := range state.ServerGroups {
			preview.Servers = append(preview.Servers, group.preview(servers))
		}
		view.Subscriptions = append(view.Subscriptions, preview)
	}
	data, err := json.Marshal(view)
	return string(data), err
}
