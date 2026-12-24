package opml

import (
	"encoding/xml"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
)

// UserSubscriptions bundles a user's blogger groups and tracked sites for OPML export.
type UserSubscriptions struct {
	UserID        string
	Username      string
	DisplayName   string
	OnlyMonitored bool
	Groups        []meta.SiteGroup
	Sites         []meta.Site
}

type document struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    head     `xml:"head"`
	Body    body     `xml:"body"`
}

type head struct {
	Title       string `xml:"title"`
	DateCreated string `xml:"dateCreated,omitempty"`
}

type body struct {
	Outlines []outline `xml:"outline"`
}

type outline struct {
	Text        string    `xml:"text,attr"`
	Title       string    `xml:"title,attr,omitempty"`
	Type        string    `xml:"type,attr,omitempty"`
	XMLURL      string    `xml:"xmlUrl,attr,omitempty"`
	HTMLURL     string    `xml:"htmlUrl,attr,omitempty"`
	Description string    `xml:"description,attr,omitempty"`
	Outlines    []outline `xml:"outline,omitempty"`
}

// MarshalUser renders a single user's tracked bloggers as OPML 2.0 XML.
func MarshalUser(sub UserSubscriptions) ([]byte, error) {
	label := sub.DisplayName
	if strings.TrimSpace(label) == "" {
		label = sub.Username
	}
	title := "芸阁追踪站点"
	sites := sub.Sites
	if sub.OnlyMonitored {
		title = "芸阁监控中追踪站点"
		sites = meta.FilterMonitoredSites(sites)
	}
	if label != "" {
		title += " - " + label
	}
	doc := document{
		Version: "2.0",
		Head: head{
			Title:       title,
			DateCreated: time.Now().UTC().Format(time.RFC1123Z),
		},
		Body: body{
			Outlines: buildGroupOutlines(sub.Groups, sites),
		},
	}
	return encodeDoc(doc)
}

// MarshalAllUsers renders multiple users' tracked bloggers grouped by user folder as OPML 2.0 XML.
func MarshalAllUsers(subs []UserSubscriptions) ([]byte, error) {
	outlines := make([]outline, 0, len(subs))
	allMonitored := len(subs) > 0
	for _, sub := range subs {
		if !sub.OnlyMonitored {
			allMonitored = false
		}
		sites := sub.Sites
		if sub.OnlyMonitored {
			sites = meta.FilterMonitoredSites(sites)
		}
		children := buildGroupOutlines(sub.Groups, sites)
		if len(children) == 0 {
			continue
		}
		label := strings.TrimSpace(sub.DisplayName)
		if label == "" || label == sub.Username {
			label = sub.Username
		} else if sub.Username != "" {
			label = label + " (" + sub.Username + ")"
		}
		outlines = append(outlines, outline{
			Text:     label,
			Title:    label,
			Outlines: children,
		})
	}
	headTitle := "芸阁全员追踪站点汇总"
	if allMonitored {
		headTitle = "芸阁全员监控中追踪站点汇总"
	}
	doc := document{
		Version: "2.0",
		Head: head{
			Title:       headTitle,
			DateCreated: time.Now().UTC().Format(time.RFC1123Z),
		},
		Body: body{Outlines: outlines},
	}
	return encodeDoc(doc)
}

func buildGroupOutlines(groups []meta.SiteGroup, sites []meta.Site) []outline {
	byGroup := make(map[string][]outline)
	var ungrouped []outline
	groupNames := make(map[string]string, len(groups))
	for _, g := range groups {
		groupNames[g.ID] = g.Name
	}

	for _, s := range sites {
		if s.Mode != "tracked" {
			continue
		}
		o := siteOutline(s)
		if s.GroupID != "" {
			if _, ok := groupNames[s.GroupID]; ok {
				byGroup[s.GroupID] = append(byGroup[s.GroupID], o)
				continue
			}
		}
		ungrouped = append(ungrouped, o)
	}

	var out []outline
	for _, g := range groups {
		children := byGroup[g.ID]
		if len(children) == 0 {
			continue
		}
		out = append(out, outline{
			Text:     g.Name,
			Title:    g.Name,
			Outlines: children,
		})
	}
	out = append(out, ungrouped...)
	return out
}

func siteOutline(s meta.Site) outline {
	title := strings.TrimSpace(s.Title)
	if title == "" {
		title = s.Host
	}
	xmlURL := strings.TrimSpace(s.Config.RSSURL)
	if xmlURL == "" {
		xmlURL = strings.TrimSpace(s.BaseURL)
	}
	return outline{
		Text:        title,
		Title:       title,
		Type:        "rss",
		XMLURL:      xmlURL,
		HTMLURL:     strings.TrimSpace(s.BaseURL),
		Description: strings.TrimSpace(s.Description),
	}
}

func encodeDoc(doc document) ([]byte, error) {
	raw, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), raw...), nil
}
