package security

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var allowedHTMLTags = map[string]bool{
	"article": true, "section": true, "main": true, "header": true, "footer": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"p": true, "br": true, "hr": true, "blockquote": true, "pre": true, "code": true,
	"em": true, "strong": true, "b": true, "i": true, "u": true, "s": true,
	"del": true, "ins": true, "mark": true, "small": true, "sub": true, "sup": true,
	"kbd": true, "samp": true, "var": true, "abbr": true, "cite": true, "q": true,
	"ul": true, "ol": true, "li": true, "dl": true, "dt": true, "dd": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "th": true, "td": true, "caption": true,
	"figure": true, "figcaption": true, "picture": true, "img": true,
	"a": true, "span": true, "div": true,
	"details": true, "summary": true,
	"math": true, "semantics": true, "mrow": true, "mi": true, "mo": true, "mn": true,
	"msup": true, "msub": true, "mfrac": true, "annotation": true,
}

var dropSubtreeHTMLTags = map[string]bool{
	"script": true, "style": true, "iframe": true, "object": true, "embed": true,
	"form": true, "input": true, "button": true, "select": true, "textarea": true,
	"noscript": true, "base": true, "meta": true, "link": true, "applet": true,
}

var allowedHTMLAttrs = map[string]map[string]bool{
	"*":          {"class": true, "id": true, "title": true, "dir": true, "lang": true},
	"a":          {"href": true, "rel": true, "target": true},
	"img":        {"src": true, "alt": true, "width": true, "height": true, "loading": true},
	"td":         {"colspan": true, "rowspan": true, "align": true},
	"th":         {"colspan": true, "rowspan": true, "scope": true, "align": true},
	"ol":         {"start": true, "type": true, "reversed": true},
	"details":    {"open": true},
	"annotation": {"encoding": true},
	"math":       {"display": true, "xmlns": true},
}

var allowedSVGTags = map[string]bool{
	"svg": true, "g": true, "path": true, "circle": true, "ellipse": true,
	"rect": true, "line": true, "polyline": true, "polygon": true,
	"text": true, "tspan": true, "defs": true, "clippath": true, "mask": true,
	"lineargradient": true, "radialgradient": true, "stop": true,
	"symbol": true, "title": true, "desc": true, "marker": true, "pattern": true,
}

var dropSubtreeSVGTags = map[string]bool{
	"script": true, "foreignobject": true, "image": true, "feimage": true, "iframe": true, "object": true,
}

var allowedSVGAttrs = map[string]bool{
	"xmlns": true, "xmlns:xlink": true, "version": true, "id": true, "class": true,
	"viewbox": true, "preserveaspectratio": true, "width": true, "height": true,
	"x": true, "y": true, "x1": true, "y1": true, "x2": true, "y2": true,
	"cx": true, "cy": true, "r": true, "rx": true, "ry": true,
	"d": true, "points": true, "transform": true, "clip-path": true, "clip-rule": true,
	"mask": true, "fill": true, "fill-opacity": true, "fill-rule": true,
	"stroke": true, "stroke-width": true, "stroke-opacity": true,
	"stroke-linecap": true, "stroke-linejoin": true, "stroke-dasharray": true,
	"stroke-dashoffset": true, "stroke-miterlimit": true, "opacity": true,
	"offset": true, "stop-color": true, "stop-opacity": true,
	"gradientunits": true, "gradienttransform": true, "spreadmethod": true,
	"patternunits": true, "markerwidth": true, "markerheight": true,
	"refx": true, "refy": true, "orient": true, "marker-start": true, "marker-end": true,
	"font-family": true, "font-size": true, "font-weight": true, "font-style": true,
	"text-anchor": true, "dominant-baseline": true, "dx": true, "dy": true,
	"role": true, "aria-label": true, "aria-hidden": true,
	"href": true, "xlink:href": true,
}

// SanitizeHTML strips scripts, event handlers, dangerous URLs, and active elements
// while keeping semantic content such as tables, footnotes, details, code, and images.
func SanitizeHTML(raw string) (string, error) {
	nodes, err := html.ParseFragment(strings.NewReader(raw), &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Body,
		Data:     "body",
	})
	if err != nil {
		return "", fmt.Errorf("parse html fragment: %w", err)
	}
	var out bytes.Buffer
	for _, n := range nodes {
		cleanHTMLNode(n)
		if n.Type == html.ElementNode && dropSubtreeHTMLTags[strings.ToLower(n.Data)] {
			continue
		}
		if err := html.Render(&out, n); err != nil {
			return "", fmt.Errorf("render sanitized html: %w", err)
		}
	}
	return out.String(), nil
}

func cleanHTMLNode(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case html.CommentNode:
			n.RemoveChild(c)
		case html.ElementNode:
			tag := strings.ToLower(c.Data)
			if dropSubtreeHTMLTags[tag] {
				n.RemoveChild(c)
				c = next
				continue
			}
			if !allowedHTMLTags[tag] {
				// Unwrap disallowed layout containers while preserving safe children.
				cleanHTMLNode(c)
				for gc := c.FirstChild; gc != nil; {
					gnext := gc.NextSibling
					c.RemoveChild(gc)
					n.InsertBefore(gc, c)
					gc = gnext
				}
				n.RemoveChild(c)
				c = next
				continue
			}
			c.Attr = filterHTMLAttrs(tag, c.Attr)
			cleanHTMLNode(c)
		default:
			cleanHTMLNode(c)
		}
		c = next
	}
}

func filterHTMLAttrs(tag string, attrs []html.Attribute) []html.Attribute {
	tagAllowed := allowedHTMLAttrs[tag]
	globalAllowed := allowedHTMLAttrs["*"]
	kept := make([]html.Attribute, 0, len(attrs))
	hasBlankTarget := false
	relIdx := -1

	for _, a := range attrs {
		key := strings.ToLower(a.Key)
		if strings.HasPrefix(key, "on") {
			continue
		}
		if !globalAllowed[key] && (tagAllowed == nil || !tagAllowed[key]) {
			continue
		}
		if key == "href" || key == "src" {
			val := strings.TrimSpace(a.Val)
			if !isSafeAttrURL(val, key == "src") {
				continue
			}
			a.Val = val
		}
		if tag == "a" && key == "target" && strings.EqualFold(strings.TrimSpace(a.Val), "_blank") {
			hasBlankTarget = true
		}
		if tag == "a" && key == "rel" {
			relIdx = len(kept)
		}
		kept = append(kept, a)
	}
	if hasBlankTarget {
		if relIdx >= 0 {
			kept[relIdx].Val = "noopener noreferrer"
		} else {
			kept = append(kept, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
		}
	}
	return kept
}

func isSafeAttrURL(raw string, isImageSrc bool) bool {
	if raw == "" {
		return false
	}
	// Reject protocol-relative URLs (e.g. //evil.com/x.png).
	if strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "\\\\") {
		return false
	}
	if strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		return true
	}
	if strings.HasPrefix(raw, "/") {
		return true
	}
	// Disallow control characters and obfuscated schemes.
	compact := strings.Map(func(r rune) rune {
		if r <= 0x20 {
			return -1
		}
		return r
	}, strings.ToLower(raw))
	if strings.HasPrefix(compact, "javascript:") || strings.HasPrefix(compact, "vbscript:") {
		return false
	}
	if strings.HasPrefix(compact, "data:") {
		return isImageSrc && strings.HasPrefix(compact, "data:image/") && !strings.HasPrefix(compact, "data:image/svg")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "" {
		return true
	}
	// Keep offline clean.html free of remote tracking image loads.
	if isImageSrc {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "mailto":
		return true
	default:
		return false
	}
}

// SanitizeSVG cleans an SVG document using a strict XML token whitelist so SVG
// camelCase element/attribute names (e.g. viewBox, linearGradient) remain intact.
func SanitizeSVG(raw []byte) ([]byte, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out bytes.Buffer
	enc := xml.NewEncoder(&out)

	sawSVG := false
	// Stack tracks whether each open element is allowed (0=allowed, 1=dropped subtree).
	dropDepth := 0
	var keptStack []string

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse svg xml: %w", err)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if dropDepth > 0 {
				dropDepth++
				continue
			}
			if dropSubtreeSVGTags[local] || !allowedSVGTags[local] {
				dropDepth = 1
				continue
			}
			if local == "svg" {
				sawSVG = true
			}
			start := xml.StartElement{
				Name: xml.Name{Local: t.Name.Local},
				Attr: filterSVGXMLAttrs(local, t.Attr),
			}
			if err := enc.EncodeToken(start); err != nil {
				return nil, fmt.Errorf("encode svg start tag: %w", err)
			}
			keptStack = append(keptStack, t.Name.Local)

		case xml.EndElement:
			if dropDepth > 0 {
				dropDepth--
				continue
			}
			if len(keptStack) == 0 {
				continue
			}
			expected := keptStack[len(keptStack)-1]
			keptStack = keptStack[:len(keptStack)-1]
			if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: expected}}); err != nil {
				return nil, fmt.Errorf("encode svg end tag: %w", err)
			}

		case xml.CharData:
			if dropDepth > 0 || len(keptStack) == 0 {
				continue
			}
			if err := enc.EncodeToken(t.Copy()); err != nil {
				return nil, fmt.Errorf("encode svg text: %w", err)
			}

		case xml.Comment, xml.ProcInst, xml.Directive:
			// Strip comments, processing instructions, and DOCTYPE/entity directives.
			continue
		}
	}

	if err := enc.Flush(); err != nil {
		return nil, fmt.Errorf("flush sanitized svg: %w", err)
	}
	if !sawSVG {
		return nil, fmt.Errorf("missing <svg> root element")
	}
	return out.Bytes(), nil
}

func filterSVGXMLAttrs(tag string, attrs []xml.Attr) []xml.Attr {
	kept := make([]xml.Attr, 0, len(attrs))
	hasXMLNS := false
	for _, a := range attrs {
		fullName := a.Name.Local
		if a.Name.Space != "" {
			space := a.Name.Space
			if space == "http://www.w3.org/1999/xlink" {
				fullName = "xlink:" + a.Name.Local
			} else if space == "xmlns" {
				fullName = "xmlns:" + a.Name.Local
			} else if a.Name.Local == "xmlns" || space == "http://www.w3.org/2000/svg" {
				fullName = a.Name.Local
			} else {
				fullName = space + ":" + a.Name.Local
			}
		}
		key := strings.ToLower(fullName)
		if strings.HasPrefix(key, "on") || key == "style" {
			continue
		}
		if !allowedSVGAttrs[key] {
			continue
		}
		if key == "href" || key == "xlink:href" {
			// Only allow internal fragment references inside SVG.
			if !strings.HasPrefix(strings.TrimSpace(a.Value), "#") {
				continue
			}
		}
		if key == "fill" || key == "stroke" || key == "clip-path" || key == "mask" || key == "marker-start" || key == "marker-end" {
			lv := strings.ToLower(strings.TrimSpace(a.Value))
			if strings.Contains(lv, "url(") && !strings.Contains(lv, "url(#") {
				continue
			}
		}
		if key == "xmlns" {
			hasXMLNS = true
			a.Value = "http://www.w3.org/2000/svg"
			fullName = "xmlns"
		}
		kept = append(kept, xml.Attr{
			Name:  xml.Name{Local: fullName},
			Value: a.Value,
		})
	}
	if tag == "svg" && !hasXMLNS {
		kept = append(kept, xml.Attr{
			Name:  xml.Name{Local: "xmlns"},
			Value: "http://www.w3.org/2000/svg",
		})
	}
	return kept
}
