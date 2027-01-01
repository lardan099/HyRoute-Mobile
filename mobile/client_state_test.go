package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTLSRejectionMessageOnImportAndRefresh(t *testing.T) {
	const insecure = "hy2://dummy-password@unverified.example:443?insecure=1\nvmess://unsupported"
	const message = "В подписке нет серверов с проверкой подлинности TLS."
	_, issue := AddClientSubscription("", insecure, false)
	if issue == nil || !strings.HasPrefix(issue.Error(), "нет серверов с проверкой подлинности") {
		t.Fatalf("unexpected import result: %v", issue)
	}
	if got := SubscriptionImportMessage(issue.Error()); got != message {
		t.Errorf("unsafe or generic import reason: %q", got)
	}
	raw, err := AddClientSubscription("", "hy2://fixture@old.example:443#Old", false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1795500000, 0)
	old := state.Subscriptions[0]
	old.URL, old.RefreshedAt = "https://example.test/private-token", now.Add(-48*time.Hour).Unix()
	state.Subscriptions[0] = old
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(string) (string, error) { return ImportSubscription([]byte(insecure)) }
	for _, automatic := range []bool{false, true} {
		var updated string
		if automatic {
			updated, err = autoRefreshSubscriptions(context.Background(), string(data), now,
				func(_ context.Context, url string) (string, error) { return fetch(url) })
		} else {
			updated, err = attemptClientSubscriptionRefresh(state, 0, now, fetch)
		}
		if err != nil {
			t.Fatal(err)
		}
		saved, err := decodeClientState(updated)
		if err != nil {
			t.Fatal(err)
		}
		item := saved.Subscriptions[0]
		if !item.RefreshFailed || item.RefreshedAt != old.RefreshedAt || item.AttemptedAt != now.Unix() ||
			!reflect.DeepEqual(old.Snapshot, item.Snapshot) || saved.Settings.Selected != state.Settings.Selected {
			t.Fatal("rejected update changed the last working subscription")
		}
		view, err := ClientStateView(updated)
		if err != nil || !strings.Contains(view, message) || strings.Contains(view, "private-token") ||
			strings.Contains(view, "dummy-password") || strings.Contains(view, "unverified.example") {
			t.Errorf("automatic=%t: incorrect client diagnostic %q", automatic, item.RefreshIssue)
		}
	}
}

func TestAutomaticSubscriptionRefreshPreservesFailuresAndLocalInputs(t *testing.T) {
	const server = "vless://test-user@regular.example:443?security=tls#Regular"
	raw, err := AddClientSubscription("", server, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	local := state.Subscriptions[0]
	now := time.Now().Truncate(time.Second)
	success := local
	success.ID, success.URL = "renewed", "https://example.test/renewed"
	failure := local
	failure.ID, failure.URL = "failed", "https://example.test/failed"
	recent := local
	recent.ID, recent.URL, recent.RefreshedAt = "fresh", "https://example.test/fresh", now.Unix()
	state.Subscriptions = []savedSubscription{local, success, failure, recent}
	fresh, err := ImportSubscription([]byte(server + "\n" + strings.ReplaceAll(server, "regular.example", "new.example")))
	if err != nil {
		t.Fatal(err)
	}
	var requested []string
	fetch := func(_ context.Context, address string) (string, error) {
		requested = append(requested, address)
		if address == success.URL {
			return fresh, nil
		}
		return "", errors.New("unavailable")
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := autoRefreshSubscriptions(context.Background(), string(data), now, fetch)
	if err != nil {
		t.Fatal(err)
	}
	result, err := decodeClientState(updated)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(requested, []string{success.URL, failure.URL}) {
		t.Fatalf("updated wrong subscriptions: %v", requested)
	}
	if len(result.Subscriptions[1].Snapshot.Servers) != 2 || result.Subscriptions[1].RefreshedAt != now.Unix() {
		t.Fatal("successful refresh did not update the snapshot and timestamp")
	}
	if !reflect.DeepEqual(result.Subscriptions[2].Snapshot, failure.Snapshot) || result.Subscriptions[2].AttemptedAt != now.Unix() {
		t.Fatal("failed refresh must retain the old snapshot and save a retry timestamp")
	}
	requested = nil
	if current, err := autoRefreshSubscriptions(context.Background(), updated, now.Add(5*time.Minute), fetch); err != nil || current != updated || len(requested) != 0 {
		t.Fatalf("subscriptions were retried early: %v, %v", requested, err)
	}
	if _, err := autoRefreshSubscriptions(context.Background(), updated, now.Add(time.Hour), fetch); err != nil ||
		!reflect.DeepEqual(requested, []string{failure.URL}) {
		t.Fatalf("failed subscription did not become due: %v, %v", requested, err)
	}
}

func TestCancelledRefreshDoesNotMarkSubscriptionFailedOrDelayRetry(t *testing.T) {
	const raw = `{"subscriptions":[{"id":"one","url":"https://example.test/one"},{"id":"two","url":"https://example.test/two"}]}`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, err := autoRefreshSubscriptions(ctx, raw, time.Now(), func(context.Context, string) (string, error) {
		cancel()
		return "", context.Canceled
	})
	if err != nil || got != raw {
		t.Fatalf("cancelled refresh changed state: %s %v", got, err)
	}
}

func TestSubscriptionCardShowsUsageAndPersistsFailedAttempt(t *testing.T) {
	const server = "vless://test-user@regular.example:443?security=tls#Regular"
	raw, err := AddClientSubscription("", server, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	old := state.Subscriptions[0]
	now := time.Unix(1795400000, 0)
	state.Subscriptions[0].URL = "https://example.test/private-token"
	state.Subscriptions[0].RefreshedAt = now.Unix()
	state.Subscriptions[0].Snapshot.UserInfo = "upload=2; download=3; total=10; expire=1893456000"
	updated, err := attemptClientSubscriptionRefresh(state, 0, now, func(string) (string, error) {
		return "", errors.New("сервер подписки ответил HTTP 403")
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := ClientStateView(updated)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Subscriptions []subscriptionPreview }
	if err := json.Unmarshal([]byte(view), &got); err != nil {
		t.Fatal(err)
	}
	item := got.Subscriptions[0]
	if !item.RefreshFailed || item.RefreshIssue != "Сервер подписки ответил HTTP 403." ||
		item.RefreshedAt != now.Unix() || item.AttemptedAt != now.Unix() ||
		item.UsedBytes == nil || *item.UsedBytes != 5 || item.LimitBytes == nil || *item.LimitBytes != 10 ||
		item.ExpiresAt == nil || *item.ExpiresAt != 1893456000 || item.Servers[0].ID != old.Snapshot.Servers[0].ID {
		t.Fatalf("incorrect subscription summary: %+v", item)
	}
	if strings.Contains(view, "private-token") || strings.Contains(view, "test-user") {
		t.Fatal("subscription details exposed credentials")
	}
	restored, err := decodeClientState(updated)
	if err != nil {
		t.Fatal(err)
	}
	success, err := attemptClientSubscriptionRefresh(restored, 0, now.Add(time.Minute), func(string) (string, error) {
		return ImportSubscription([]byte(server))
	})
	if err != nil || strings.Contains(success, "refreshIssue") || strings.Contains(success, "refreshFailed") {
		t.Fatalf("successful retry did not clear the error: %v", err)
	}
}

func TestRefreshKeepsAutoAndUpdatesOtherServersWhenPanelOmitsBalance(t *testing.T) {
	raw, err := AddClientSubscription("", testXrayBalance, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	state.Subscriptions[0].URL = "https://example.test/one"
	selected := state.Settings.Selected
	now := time.Now().Truncate(time.Second)
	const fallback = "vless://test-node@placeholder.example:443?security=tls#Автовыбор"
	updated, err := attemptClientSubscriptionRefresh(state, 0, now, func(string) (string, error) {
		return ImportSubscription([]byte(fallback + "\nhy2://fixture@new.example:443#New"))
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := decodeClientState(updated)
	if err != nil {
		t.Fatal(err)
	}
	item := current.Subscriptions[0]
	servers := item.Snapshot.Servers
	if len(servers) != 2 || servers[0].ID != selected || servers[0].Balance == nil || servers[0].Missing ||
		servers[1].Host != "new.example" || item.RefreshFailed || item.RefreshIssue == "" || current.Settings.Selected != selected {
		t.Fatal("partial refresh lost the active balancer, hid the warning or discarded new servers")
	}
	view, err := ClientStateView(updated)
	if err != nil || !strings.Contains(view, item.RefreshIssue) || strings.Contains(view, "placeholder.example") {
		t.Fatal("partial refresh presented a fallback instead of a warning")
	}
	restored, err := autoRefreshSubscriptions(context.Background(), updated, now.Add(time.Hour), func(context.Context, string) (string, error) {
		return ImportSubscription([]byte(testXrayBalance))
	})
	if err != nil || strings.Contains(restored, "refreshIssue") {
		t.Fatal("full refresh did not retry and clear the warning")
	}
}

func TestMissingBalanceDoesNotAbortOtherAutomaticUpdates(t *testing.T) {
	raw, err := AddClientSubscription("", testXrayBalance, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = AddClientSubscription(raw, "hy2://fixture@old.example:443#Old", false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	state.Subscriptions[0].URL = "https://example.test/one"
	state.Subscriptions[1].URL = "https://example.test/two"
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	got, err := autoRefreshSubscriptions(context.Background(), string(data), time.Now(), func(_ context.Context, url string) (string, error) {
		if url == state.Subscriptions[0].URL {
			return ImportSubscription([]byte("vless://test-node@placeholder.example:443?security=tls#Автовыбор"))
		}
		return ImportSubscription([]byte("hy2://fixture@new.example:443#New"))
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := decodeClientState(got)
	if err != nil {
		t.Fatal(err)
	}
	first := updated.Subscriptions[0]
	if !first.RefreshFailed || first.RefreshIssue == "" || !reflect.DeepEqual(first.Snapshot, state.Subscriptions[0].Snapshot) ||
		updated.Subscriptions[1].Snapshot.Servers[0].Host != "new.example" {
		t.Fatal("placeholder displaced the balancer or blocked another subscription")
	}
}

func TestRefreshSnapshotAddsAutoWithoutChangingExistingSelection(t *testing.T) {
	const ordinary = "vless://test-user@regular.example:443?security=tls#Regular"
	raw, err := AddClientSubscription("", ordinary, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeClientState(raw)
	if err != nil {
		t.Fatal(err)
	}
	state.Subscriptions[0].URL = "https://example.org/subscription-token"
	id := state.Subscriptions[0].ID
	selected := state.Settings.Selected
	base, err := ImportSubscription([]byte(ordinary))
	if err != nil {
		t.Fatal(err)
	}
	alternate, err := ImportSubscription([]byte(testXrayLeastPing))
	if err != nil {
		t.Fatal(err)
	}
	var panel importedSubscription
	if err := json.Unmarshal([]byte(alternate), &panel); err != nil {
		t.Fatal(err)
	}
	fresh, err := appendPanelBalances(base, panel.Servers)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := mergeClientSubscription(state, 0, fresh)
	if err != nil {
		t.Fatal(err)
	}
	view, err := ClientStateView(updated)
	if err != nil {
		t.Fatal(err)
	}
	var displayed struct {
		Subscriptions []subscriptionPreview `json:"subscriptions"`
		Settings      clientSettings        `json:"settings"`
	}
	if err := json.Unmarshal([]byte(view), &displayed); err != nil {
		t.Fatal(err)
	}
	item := displayed.Subscriptions[0]
	if item.ID != id || !item.CanRefresh || len(item.Servers) != 2 || item.Servers[0].BalanceStrategy != "leastPing" ||
		item.Servers[1].ID != selected || displayed.Settings.Selected != selected || strings.Contains(view, "subscription-token") {
		t.Fatal("refresh lost a selection, duplicated a subscription or exposed its link")
	}
}

func TestClientStatePreservesProfilesAndStripsCredentials(t *testing.T) {
	state, err := AddClientSubscription("", strings.Replace(testXrayBalance, "Автовыбор", "АВТО", 1), false)
	if err != nil {
		t.Fatal(err)
	}
	view, err := ClientStateView(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state, "test-nl") || strings.Contains(view, "test-nl") {
		t.Fatal("connection credentials must be confined to the stored snapshot")
	}
	var before struct {
		Subscriptions []subscriptionPreview `json:"subscriptions"`
	}
	if err := json.Unmarshal([]byte(view), &before); err != nil {
		t.Fatal(err)
	}
	item := before.Subscriptions[0]
	server := item.Servers[0]
	if item.ID == "" || !server.Balance || server.Name != "АВТО" {
		t.Fatalf("unexpected subscription preview: %+v", item)
	}
	settings := `{"selected":"` + server.ID + `","routing":{"defaultAction":"direct"},"appScope":"only","appPackages":["org.example.app"]}`
	state, err = SaveClientSettings(state, settings, true)
	if err != nil {
		t.Fatal(err)
	}
	view, err = ClientStateView(state)
	if err != nil {
		t.Fatal(err)
	}
	var after struct {
		Subscriptions []subscriptionPreview `json:"subscriptions"`
		Settings      clientSettings        `json:"settings"`
	}
	if err := json.Unmarshal([]byte(view), &after); err != nil {
		t.Fatal(err)
	}
	if after.Subscriptions[0].ID != item.ID || after.Subscriptions[0].Servers[0] != server ||
		after.Settings.Selected != server.ID || after.Settings.AppScope != "only" {
		t.Fatalf("profile or settings changed: %+v", after)
	}
	if _, err := SaveClientSettings(state, `{"routing":{"rules":[{"domains":["999.1.1.1/8"],"action":"direct"}]}}`, true); err == nil {
		t.Fatal("invalid routing settings were accepted")
	}
}
