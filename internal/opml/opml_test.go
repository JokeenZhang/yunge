package opml

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestMarshalUserAndAllUsers(t *testing.T) {
	subA := UserSubscriptions{
		UserID:      "u1",
		Username:    "alice",
		DisplayName: "Alice",
		Groups: []meta.SiteGroup{
			{ID: "g1", Name: "Go & Rust"},
		},
		Sites: []meta.Site{
			{
				ID: "s1", GroupID: "g1", Host: "blog.a.dev", Title: "Alice Blog",
				BaseURL: "https://blog.a.dev", Mode: "tracked",
				Config: meta.SiteConfig{RSSURL: "https://blog.a.dev/feed.xml"},
			},
			{
				ID: "s2", Host: "no-rss.example", Title: "No RSS",
				BaseURL: "https://no-rss.example", Mode: "tracked",
			},
			{
				ID: "s3", Host: "adhoc.example", Title: "Should Skip",
				BaseURL: "https://adhoc.example", Mode: "adhoc",
			},
		},
	}

	raw, err := MarshalUser(subA)
	if err != nil {
		t.Fatalf("MarshalUser: %v", err)
	}
	if !strings.Contains(string(raw), `xmlUrl="https://blog.a.dev/feed.xml"`) {
		t.Fatalf("expected RSS URL in output: %s", raw)
	}
	if !strings.Contains(string(raw), `xmlUrl="https://no-rss.example"`) {
		t.Fatalf("expected fallback BaseURL as xmlUrl: %s", raw)
	}
	if strings.Contains(string(raw), "Should Skip") {
		t.Fatalf("adhoc site must not appear in OPML: %s", raw)
	}
	var parsed document
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("output XML invalid: %v", err)
	}
	if parsed.Version != "2.0" || len(parsed.Body.Outlines) != 2 {
		t.Fatalf("unexpected OPML structure: version=%s outlines=%d", parsed.Version, len(parsed.Body.Outlines))
	}

	allRaw, err := MarshalAllUsers([]UserSubscriptions{
		subA,
		{UserID: "u2", Username: "empty"},
	})
	if err != nil {
		t.Fatalf("MarshalAllUsers: %v", err)
	}
	var parsedAll document
	if err := xml.Unmarshal(allRaw, &parsedAll); err != nil {
		t.Fatalf("all-users XML invalid: %v", err)
	}
	if len(parsedAll.Body.Outlines) != 1 || parsedAll.Body.Outlines[0].Text != "Alice (alice)" {
		t.Fatalf("unexpected all-users outlines: %+v", parsedAll.Body.Outlines)
	}
}
