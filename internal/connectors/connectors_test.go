package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFeedRSSAndAtom(t *testing.T) {
	rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>My Blog</title><item><title>Post 1</title><link>https://blog.test/posts/1</link><pubDate>Mon, 01 Dec 2025 00:00:00 GMT</pubDate></item></channel></rss>`
	title, items, err := ParseFeed([]byte(rss))
	if err != nil || title != "My Blog" || len(items) != 1 {
		t.Fatalf("unexpected rss parse: title=%q items=%+v err=%v", title, items, err)
	}

	atom := `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Atom Feed</title><entry><title>Entry 1</title><link rel="alternate" href="https://blog.test/entries/1"/><updated>2025-12-02T00:00:00Z</updated></entry></feed>`
	title, items, err = ParseFeed([]byte(atom))
	if err != nil || title != "Atom Feed" || len(items) != 1 {
		t.Fatalf("unexpected atom parse: title=%q items=%+v err=%v", title, items, err)
	}
}

func TestParseNetscapeBookmarksAndLinkding(t *testing.T) {
	html := `<!DOCTYPE NETSCAPE-Bookmark-file-1><DL><DT><A HREF="https://a.example.com/1?utm_source=x">One</A><DT><A HREF="javascript:void(0)">Skip</A><DT><A HREF="https://b.example.com/2">Two</A></DL>`
	items, err := ParseNetscapeBookmarks(strings.NewReader(html))
	if err != nil || len(items) != 2 {
		t.Fatalf("expected 2 bookmarks, got %+v err=%v", items, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token my-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"next": "",
			"results": []map[string]string{
				{"url": "https://saved.example.com/post", "title": "Saved"},
			},
		})
	}))
	defer srv.Close()

	ld, err := FetchLinkdingBookmarks(context.Background(), srv.URL, "my-key", srv.Client())
	if err != nil || len(ld) != 1 || ld[0].URL != "https://saved.example.com/post" {
		t.Fatalf("unexpected linkding result: %+v err=%v", ld, err)
	}
}
