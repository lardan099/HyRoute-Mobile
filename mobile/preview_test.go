package mobile

import (
	"strings"
	"testing"
)

func TestPreviewSubscriptionOmitsCredentials(t *testing.T) {
	raw, err := PreviewSubscription("hy2://test-preview-secret@preview.example:443?obfs=gecko&obfs-password=mask-secret#Preview", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "secret") || !strings.Contains(raw, "preview.example") || !strings.Contains(raw, "HYSTERIA2 / GECKO / UDP") {
		t.Fatal("preview must contain server metadata and omit credentials")
	}
}
