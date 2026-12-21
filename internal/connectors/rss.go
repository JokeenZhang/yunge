package connectors

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"strings"
)

// FeedItem represents a normalized entry from an RSS 2.0 or Atom feed.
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

// ParseFeed parses RSS 2.0 or Atom XML bytes into a normalized slice of FeedItem.
func ParseFeed(data []byte) (string, []FeedItem, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return "", nil, fmt.Errorf("empty feed body")
	}

	var rss rssDoc
	if err := xml.Unmarshal(trimmed, &rss); err == nil && len(rss.Channel.Items) > 0 {
		items := make([]FeedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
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
