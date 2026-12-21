package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/security"
)

const maxImportBookmarks = 2000

// BookmarkItem represents an imported bookmark URL and optional title.
type BookmarkItem struct {
	URL   string
	Title string
}

// ParseNetscapeBookmarks parses an exported Netscape bookmarks.html stream into HTTP(S) URLs.
func ParseNetscapeBookmarks(r io.Reader) ([]BookmarkItem, error) {
	doc, err := goquery.NewDocumentFromReader(io.LimitReader(r, security.MaxHTMLBytes))
	if err != nil {
		return nil, fmt.Errorf("parse bookmarks html: %w", err)
	}
	seen := make(map[string]struct{})
	var out []BookmarkItem
	doc.Find("a[href]").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		if len(out) >= maxImportBookmarks {
			return false
		}
		raw := strings.TrimSpace(a.AttrOr("href", ""))
		canon, _, err := capture.CanonicalizeURL(raw)
		if err != nil {
			return true
		}
		if _, dup := seen[canon]; dup {
			return true
		}
		seen[canon] = struct{}{}
		out = append(out, BookmarkItem{
			URL:   canon,
			Title: strings.TrimSpace(a.Text()),
		})
		return true
	})
	return out, nil
}

// FetchLinkdingBookmarks pulls bookmarks one-way from a self-hosted Linkding API endpoint.
func FetchLinkdingBookmarks(ctx context.Context, baseURL, apiToken string, client *http.Client) ([]BookmarkItem, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("linkding base_url is required")
	}
	if _, _, err := capture.CanonicalizeURL(baseURL); err != nil {
		return nil, fmt.Errorf("invalid linkding base_url: %w", err)
	}
	if client == nil {
		client = security.NewSafeHTTPClient(20 * time.Second)
	}

	nextURL := baseURL + "/api/bookmarks/?limit=100"
	var out []BookmarkItem
	seen := make(map[string]struct{})

	for page := 0; page < 20 && nextURL != "" && len(out) < maxImportBookmarks; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(apiToken) != "" {
			req.Header.Set("Authorization", "Token "+strings.TrimSpace(apiToken))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetch linkding page: %w", err)
		}
		body, readErr := security.ReadLimitedBody(resp, 5<<20)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("linkding returned HTTP %d", resp.StatusCode)
		}

		var payload struct {
			Next    string `json:"next"`
			Results []struct {
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode linkding response: %w", err)
		}
		for _, r := range payload.Results {
			canon, _, err := capture.CanonicalizeURL(r.URL)
			if err != nil {
				continue
			}
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			out = append(out, BookmarkItem{URL: canon, Title: strings.TrimSpace(r.Title)})
			if len(out) >= maxImportBookmarks {
				break
			}
		}
		if payload.Next == "" {
			break
		}
		// Keep pagination strictly on the same scheme and host to prevent token downgrade leaks.
		baseParsed, _ := url.Parse(baseURL)
		nextParsed, nErr := url.Parse(payload.Next)
		if nErr != nil || !strings.EqualFold(nextParsed.Scheme, baseParsed.Scheme) || !strings.EqualFold(nextParsed.Host, baseParsed.Host) {
			break
		}
		nextURL = payload.Next
	}
	return out, nil
}
