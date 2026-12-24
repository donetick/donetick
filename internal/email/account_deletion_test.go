package email

import (
	"strings"
	"testing"
)

func TestAccountDeletionBodiesCarryLinkWithTokenInFragment(t *testing.T) {
	url := accountDeletionURL("https://app.example.com", "tok_-1=")
	if url != "https://app.example.com/account/delete#token=tok_-1=" {
		t.Fatalf("unexpected url %q", url)
	}
	htmlBody, textBody := accountDeletionBodies(url)
	for _, body := range []string{htmlBody, textBody} {
		if !strings.Contains(body, url) || strings.Contains(body, "{{") {
			t.Fatalf("link not rendered in body: %s", body)
		}
	}
}
