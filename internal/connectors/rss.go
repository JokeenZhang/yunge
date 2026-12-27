package connectors

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"
)

// MaxFeedItems caps items parsed from a single RSS/Atom/JSON Feed to bound memory usage.
const MaxFeedItems = 5000

// FeedItem represents a normalized entry from an RSS 2.0, Atom, or JSON Feed.
type FeedItem struct {
	URL       string
	Title     string
	Published string
}

type rssDoc struct {
	Channel struct {
		Title string `xml:"title"`
		Items []struct {
			Title   string `xml:"title"`
			Link    string `xml:"link"`
			PubDate string `xml:"pubDate"`
		} `xml:"item"`
	} `xml:"channel"`
}

type atomDoc struct {
	Title   string `xml:"title"`
	Entries []struct {
		Title     string `xml:"title"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
		Links     []struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
	} `xml:"entry"`
}

type jsonFeedDoc struct {
	Version string `json:"version"`
	Title   string `json:"title"`
	Items   []struct {
		URL           string `json:"url"`
		ExternalURL   string `json:"external_url"`
		Title         string `json:"title"`
		DatePublished string `json:"date_published"`
		DateModified  string `json:"date_modified"`
	} `json:"items"`
}

// ParseFeed parses RSS 2.0, Atom XML, or JSON Feed 1.0/1.1 bytes into a normalized slice of FeedItem.
func ParseFeed(data []byte) (string, []FeedItem, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return "", nil, fmt.Errorf("empty feed body")
	}

	if trimmed[0] == '{' {
		var jf jsonFeedDoc
		if err := json.Unmarshal(trimmed, &jf); err == nil {
			items := make([]FeedItem, 0, len(jf.Items))
			for _, it := range jf.Items {
				if len(items) >= MaxFeedItems {
					break
				}
				link := strings.TrimSpace(it.URL)
				if link == "" {
					link = strings.TrimSpace(it.ExternalURL)
				}
				if link == "" {
					continue
				}
				pub := strings.TrimSpace(it.DatePublished)
				if pub == "" {
					pub = strings.TrimSpace(it.DateModified)
				}
				items = append(items, FeedItem{
					URL:       link,
					Title:     strings.TrimSpace(it.Title),
					Published: pub,
				})
			}
			if strings.Contains(jf.Version, "jsonfeed.org/version/") || len(items) > 0 {
				return strings.TrimSpace(jf.Title), items, nil
			}
		}
		return "", nil, fmt.Errorf("unrecognized JSON feed format")
	}

	var rss rssDoc
	if err := xml.Unmarshal(trimmed, &rss); err == nil && len(rss.Channel.Items) > 0 {
		items := make([]FeedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
			if len(items) >= MaxFeedItems {
				break
			}
			link := strings.TrimSpace(it.Link)
			if link == "" {
				continue
			}
			items = append(items, FeedItem{
				URL:       link,
				Title:     strings.TrimSpace(it.Title),
				Published: strings.TrimSpace(it.PubDate),
			})
		}
		return strings.TrimSpace(rss.Channel.Title), items, nil
	}

	var atom atomDoc
	if err := xml.Unmarshal(trimmed, &atom); err == nil && (len(atom.Entries) > 0 || atom.Title != "") {
		items := make([]FeedItem, 0, len(atom.Entries))
		for _, e := range atom.Entries {
			if len(items) >= MaxFeedItems {
				break
			}
			href := ""
			for _, l := range e.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					if strings.TrimSpace(l.Href) != "" {
						href = strings.TrimSpace(l.Href)
						break
					}
				}
			}
			if href == "" && len(e.Links) > 0 {
				href = strings.TrimSpace(e.Links[0].Href)
			}
			if href == "" {
				continue
			}
			pub := strings.TrimSpace(e.Published)
			if pub == "" {
				pub = strings.TrimSpace(e.Updated)
			}
			items = append(items, FeedItem{
				URL:       href,
				Title:     strings.TrimSpace(e.Title),
				Published: pub,
			})
		}
		return strings.TrimSpace(atom.Title), items, nil
	}

	return "", nil, fmt.Errorf("unrecognized RSS/Atom feed format")
}
