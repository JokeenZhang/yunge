package vault

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FailedImageEntry records a remote image that failed to download or ingest during capture.
// It lives in meta.json (and RevisionSnapshot / ColdBundle) so retries can recover the original
// URL without exposing remote tracking pixels in offline clean.html or bloating meta.sqlite.
type FailedImageEntry struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Alt    string `json:"alt,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// FailedImageAnchor represents a parsed failed-image comment anchor from article.md.
type FailedImageAnchor struct {
	ID     string
	Alt    string
	URL    string
	Inline bool
}

// MediaFallbackBlock represents a parsed media/embed fallback comment block from article.md.
type MediaFallbackBlock struct {
	Kind          string
	ID            string
	Platform      string
	Title         string
	URL           string
	PosterRelPath string
}

var (
	markerFenceRE = regexp.MustCompile(`^[ \t]*(` + "`{3,}" + `|~{3,})(.*)$`)
	markerIDRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	failedImgStartExactRE  = regexp.MustCompile(`^[ \t]*<!-- yunge-failed-img:start:([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	failedImgEndExactRE    = regexp.MustCompile(`^[ \t]*<!-- yunge-failed-img:end:([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	failedImgInlineSpanRE  = regexp.MustCompile(`<!-- yunge-failed-img:start:([A-Za-z0-9_-]{1,64}) -->(.*?)<!-- yunge-failed-img:end:([A-Za-z0-9_-]{1,64}) -->`)
	failedImgBlockBodyRE   = regexp.MustCompile(`^>\s*\*\*配图未离线保存\*\*：(.*?)\s*·\s*\[查看原图\]\(<([^>\s]+)>\)\s*$`)
	failedImgInlineBodyRE  = regexp.MustCompile(`^\[配图未离线保存：(.*?)\]\(<([^>\s]+)>\)$`)

	mediaStartExactRE = regexp.MustCompile(`^[ \t]*<!-- yunge-media:start:(video|audio|embed):([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	mediaEndExactRE   = regexp.MustCompile(`^[ \t]*<!-- yunge-media:end:(video|audio|embed):([A-Za-z0-9_-]{1,64}) -->[ \t]*$`)
	mediaPosterLineRE = regexp.MustCompile(`^!\[[^\]]*\]\(([^)\s]+)\)\s*$`)
	safeBlobRelRE     = regexp.MustCompile(`^\.\./\.\./\.\./\.\./_blobs/[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{64}\.[a-z0-9]{1,8}$`)
	mediaBodyWithTtlRE = regexp.MustCompile(`^>\s*\*\*([^*]+)\*\*：(.*?)\s*·\s*\[前往原站查看\]\(<([^>\s]+)>\)\s*$`)
	mediaBodyNoTtlRE  = regexp.MustCompile(`^>\s*\*\*([^*]+)\*\*\s*·\s*\[前往原站查看\]\(<([^>\s]+)>\)\s*$`)

	genericMarkerAltNames = map[string]bool{
		"":        true,
		"image":   true,
		"img":     true,
		"picture": true,
		"photo":   true,
		"figure":  true,
		"pic":     true,
		"原图":      true,
		"配图":      true,
		"图片":      true,
	}
	markerImgFileRE = regexp.MustCompile(`(?i)\.(?:png|jpe?g|gif|webp|svg|bmp|avif)$`)
)

// IsSafeRemoteHTTPURL validates that raw is an unambiguous http/https URL without
// embedded credentials, control characters, whitespace, or angle brackets/quotes.
func IsSafeRemoteHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) {
			return false
		}
		switch r {
		case '<', '>', '"', '\'', '\\':
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if u.User != nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	return true
}

// SanitizeMarkerText collapses text onto a single safe line free of comment terminators,
// markdown bracket delimiters, HTML angle brackets, and control characters.
func SanitizeMarkerText(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 120
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		switch r {
		case '<', '>', '[', ']':
			continue
		default:
			b.WriteRune(r)
		}
	}
	s := strings.Join(strings.Fields(b.String()), " ")
	for strings.Contains(s, "-->") {
		s = strings.ReplaceAll(s, "-->", "—>")
	}
	if utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:maxRunes])) + "…"
	}
	return s
}

// IsMeaningfulAlt reports whether alt conveys human text beyond empty/generic/filename noise.
func IsMeaningfulAlt(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if genericMarkerAltNames[s] {
		return false
	}
	if !strings.Contains(s, " ") && markerImgFileRE.MatchString(s) {
		return false
	}
	return true
}

// DisplayAltOrDefault returns sanitized meaningful alt text, falling back to "原图".
func DisplayAltOrDefault(raw string) string {
	clean := SanitizeMarkerText(raw, 120)
	if !IsMeaningfulAlt(clean) {
		return "原图"
	}
	return clean
}

// EscapeMarkdownAlt escapes characters that would break inline Markdown ![alt](url) syntax.
func EscapeMarkdownAlt(raw string) string {
	clean := SanitizeMarkerText(raw, 120)
	if !IsMeaningfulAlt(clean) {
		return ""
	}
	return clean
}

// IsSafeBlobRelPath validates an exact 4-level CAS relative image path.
func IsSafeBlobRelPath(p string) bool {
	return safeBlobRelRE.MatchString(p)
}

// IsSafeMarkerID checks that an anchor/block ID matches the strict token character set.
func IsSafeMarkerID(id string) bool {
	return markerIDRE.MatchString(id)
}

// FormatFailedImageMarkdown formats a recoverable failed-image anchor containing only
// stable fields (id, alt, url) so transient failure reasons do not trigger redundant revisions.
// When insideAnchor is true, emits non-link text to avoid nested Markdown links in external viewers.
func FormatFailedImageMarkdown(id, alt, rawURL string, inline bool, insideAnchor ...bool) string {
	if !IsSafeMarkerID(id) || !IsSafeRemoteHTTPURL(rawURL) {
		return ""
	}
	dispAlt := DisplayAltOrDefault(alt)
	inAnchor := len(insideAnchor) > 0 && insideAnchor[0]
	if inline {
		dispAlt = strings.ReplaceAll(dispAlt, "|", "｜")
		if inAnchor {
			return fmt.Sprintf("<!-- yunge-failed-img:start:%s -->配图未离线保存：%s<!-- yunge-failed-img:end:%s -->", id, dispAlt, id)
		}
		return fmt.Sprintf("<!-- yunge-failed-img:start:%s -->[配图未离线保存：%s](<%s>)<!-- yunge-failed-img:end:%s -->", id, dispAlt, rawURL, id)
	}
	return fmt.Sprintf("<!-- yunge-failed-img:start:%s -->\n> **配图未离线保存**：%s · [查看原图](<%s>)\n<!-- yunge-failed-img:end:%s -->", id, dispAlt, rawURL, id)
}

// FormatMediaFallbackMarkdown formats a neutral media/embed fallback block.
func FormatMediaFallbackMarkdown(kind, id, platform, title, rawURL, posterRelPath string) string {
	switch kind {
	case "video", "audio", "embed":
	default:
		return ""
	}
	if !IsSafeMarkerID(id) || !IsSafeRemoteHTTPURL(rawURL) {
		return ""
	}
	plat := SanitizeMarkerText(strings.ReplaceAll(platform, "*", ""), 40)
	if plat == "" {
		switch kind {
		case "video":
			plat = "视频内容"
		case "audio":
			plat = "音频内容"
		default:
			plat = "外部嵌入内容"
		}
	}
	ttl := SanitizeMarkerText(title, 120)
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- yunge-media:start:%s:%s -->\n", kind, id)
	if posterRelPath != "" && IsSafeBlobRelPath(posterRelPath) {
		fmt.Fprintf(&b, "![%s封面](%s)\n", plat, posterRelPath)
	}
	if ttl != "" && ttl != plat {
		fmt.Fprintf(&b, "> **%s**：%s · [前往原站查看](<%s>)\n", plat, ttl, rawURL)
	} else {
		fmt.Fprintf(&b, "> **%s** · [前往原站查看](<%s>)\n", plat, rawURL)
	}
	fmt.Fprintf(&b, "<!-- yunge-media:end:%s:%s -->", kind, id)
	return b.String()
}

// ParseFailedImageAnchorBlock parses a single matched block's body lines.
func ParseFailedImageAnchorBlock(id string, bodyLines []string) (FailedImageAnchor, bool) {
	if !IsSafeMarkerID(id) {
		return FailedImageAnchor{}, false
	}
	for _, ln := range bodyLines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if m := failedImgBlockBodyRE.FindStringSubmatch(t); len(m) == 3 && IsSafeRemoteHTTPURL(m[2]) {
			return FailedImageAnchor{
				ID:     id,
				Alt:    DisplayAltOrDefault(m[1]),
				URL:    m[2],
				Inline: false,
			}, true
		}
	}
	return FailedImageAnchor{}, false
}

// ParseFailedImageAnchorInline parses the inner content of an inline failed-image span.
func ParseFailedImageAnchorInline(id, inner string) (FailedImageAnchor, bool) {
	if !IsSafeMarkerID(id) {
		return FailedImageAnchor{}, false
	}
	if m := failedImgInlineBodyRE.FindStringSubmatch(strings.TrimSpace(inner)); len(m) == 3 && IsSafeRemoteHTTPURL(m[2]) {
		return FailedImageAnchor{
			ID:     id,
			Alt:    DisplayAltOrDefault(m[1]),
			URL:    m[2],
			Inline: true,
		}, true
	}
	return FailedImageAnchor{}, false
}

// ParseMediaFallbackBody parses a matched media fallback block's body lines.
func ParseMediaFallbackBody(kind, id string, bodyLines []string) (MediaFallbackBlock, bool) {
	if !IsSafeMarkerID(id) {
		return MediaFallbackBlock{}, false
	}
	switch kind {
	case "video", "audio", "embed":
	default:
		return MediaFallbackBlock{}, false
	}
	var poster, platform, title, rawURL string
	for _, ln := range bodyLines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if pm := mediaPosterLineRE.FindStringSubmatch(t); len(pm) == 2 && IsSafeBlobRelPath(pm[1]) {
			poster = pm[1]
			continue
		}
		if bm := mediaBodyWithTtlRE.FindStringSubmatch(t); len(bm) == 4 && IsSafeRemoteHTTPURL(bm[3]) {
			platform = strings.TrimSpace(bm[1])
			title = strings.TrimSpace(bm[2])
			rawURL = bm[3]
			continue
		}
		if bm := mediaBodyNoTtlRE.FindStringSubmatch(t); len(bm) == 3 && IsSafeRemoteHTTPURL(bm[2]) {
			platform = strings.TrimSpace(bm[1])
			rawURL = bm[2]
		}
	}
	if rawURL == "" {
		return MediaFallbackBlock{}, false
	}
	return MediaFallbackBlock{
		Kind:          kind,
		ID:            id,
		Platform:      platform,
		Title:         title,
		URL:           rawURL,
		PosterRelPath: poster,
	}, true
}

func frontmatterEndLine(lines []string) int {
	if len(lines) > 0 && strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff")) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				return i + 1
			}
		}
	}
	return 0
}

func updateFenceState(lineNoCR string, inFence *bool, fenceChar *byte, fenceLen *int) bool {
	m := markerFenceRE.FindStringSubmatch(lineNoCR)
	if m == nil {
		return false
	}
	marker := m[1]
	ch := marker[0]
	if !*inFence {
		*inFence = true
		*fenceChar = ch
		*fenceLen = len(marker)
		return true
	}
	if ch == *fenceChar && len(marker) >= *fenceLen && strings.TrimSpace(m[2]) == "" {
		*inFence = false
		*fenceChar = 0
		*fenceLen = 0
		return true
	}
	return false
}

// ParseFailedImageAnchors scans article.md (skipping YAML frontmatter and fenced code blocks)
// and returns all valid recoverable failed-image anchors in document order.
func ParseFailedImageAnchors(rawMD string) []FailedImageAnchor {
	lines := strings.Split(rawMD, "\n")
	start := frontmatterEndLine(lines)
	var out []FailedImageAnchor
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for i := start; i < len(lines); i++ {
		ln := strings.TrimSuffix(lines[i], "\r")
		if updateFenceState(ln, &inFence, &fenceChar, &fenceLen) || inFence {
			continue
		}
		if sm := failedImgStartExactRE.FindStringSubmatch(ln); len(sm) == 2 {
			id := sm[1]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				jln := strings.TrimSuffix(lines[j], "\r")
				if em := failedImgEndExactRE.FindStringSubmatch(jln); len(em) == 2 && em[1] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				if anchor, ok := ParseFailedImageAnchorBlock(id, lines[i+1:endIdx]); ok {
					out = append(out, anchor)
				}
				i = endIdx
				continue
			}
		}
		for _, m := range failedImgInlineSpanRE.FindAllStringSubmatch(ln, -1) {
			if len(m) == 4 && m[1] == m[3] {
				if anchor, ok := ParseFailedImageAnchorInline(m[1], m[2]); ok {
					out = append(out, anchor)
				}
			}
		}
	}
	return out
}

// ReplaceFailedImageAnchor replaces a failed-image anchor (block or inline) matching targetID
// with a standard Markdown local image reference, skipping frontmatter and fenced code blocks.
func ReplaceFailedImageAnchor(rawMD, targetID, alt, blobRelPath string) (string, bool) {
	if !IsSafeMarkerID(targetID) || blobRelPath == "" {
		return rawMD, false
	}
	replacement := fmt.Sprintf("![%s](%s)", EscapeMarkdownAlt(alt), blobRelPath)
	lines := strings.Split(rawMD, "\n")
	start := frontmatterEndLine(lines)
	changed := false
	inFence := false
	var fenceChar byte
	fenceLen := 0

	out := make([]string, 0, len(lines))
	out = append(out, lines[:start]...)
	for i := start; i < len(lines); i++ {
		ln := strings.TrimSuffix(lines[i], "\r")
		cr := ""
		if len(ln) < len(lines[i]) {
			cr = "\r"
		}
		if updateFenceState(ln, &inFence, &fenceChar, &fenceLen) || inFence {
			out = append(out, lines[i])
			continue
		}
		if sm := failedImgStartExactRE.FindStringSubmatch(ln); len(sm) == 2 && sm[1] == targetID {
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				jln := strings.TrimSuffix(lines[j], "\r")
				if em := failedImgEndExactRE.FindStringSubmatch(jln); len(em) == 2 && em[1] == targetID {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				out = append(out, replacement+cr)
				changed = true
				i = endIdx
				continue
			}
		}
		if strings.Contains(ln, "<!-- yunge-failed-img:start:"+targetID+" -->") {
			newLine := failedImgInlineSpanRE.ReplaceAllStringFunc(ln, func(match string) string {
				m := failedImgInlineSpanRE.FindStringSubmatch(match)
				if len(m) == 4 && m[1] == targetID && m[3] == targetID {
					changed = true
					return replacement
				}
				return match
			})
			out = append(out, newLine+cr)
			continue
		}
		out = append(out, lines[i])
	}
	if !changed {
		return rawMD, false
	}
	return strings.Join(out, "\n"), true
}

// ParseMediaFallbackBlocks scans article.md (skipping frontmatter and fenced code blocks)
// and returns all valid media fallback blocks in document order.
func ParseMediaFallbackBlocks(rawMD string) []MediaFallbackBlock {
	lines := strings.Split(rawMD, "\n")
	start := frontmatterEndLine(lines)
	var out []MediaFallbackBlock
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for i := start; i < len(lines); i++ {
		ln := strings.TrimSuffix(lines[i], "\r")
		if updateFenceState(ln, &inFence, &fenceChar, &fenceLen) || inFence {
			continue
		}
		if sm := mediaStartExactRE.FindStringSubmatch(ln); len(sm) == 3 {
			kind, id := sm[1], sm[2]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				jln := strings.TrimSuffix(lines[j], "\r")
				if em := mediaEndExactRE.FindStringSubmatch(jln); len(em) == 3 && em[1] == kind && em[2] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				if blk, ok := ParseMediaFallbackBody(kind, id, lines[i+1:endIdx]); ok {
					out = append(out, blk)
				}
				i = endIdx
				continue
			}
		}
	}
	return out
}

// StripSystemMarkersForSearch removes matched failed-image anchors (block and inline) and
// media fallback blocks outside fenced code blocks so system notices never pollute FTS5.
func StripSystemMarkersForSearch(rawMD string) string {
	lines := strings.Split(rawMD, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0

	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		ln := strings.TrimSuffix(lines[i], "\r")
		if updateFenceState(ln, &inFence, &fenceChar, &fenceLen) || inFence {
			out = append(out, lines[i])
			continue
		}
		if sm := failedImgStartExactRE.FindStringSubmatch(ln); len(sm) == 2 {
			id := sm[1]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				jln := strings.TrimSuffix(lines[j], "\r")
				if em := failedImgEndExactRE.FindStringSubmatch(jln); len(em) == 2 && em[1] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				i = endIdx
				continue
			}
		}
		if sm := mediaStartExactRE.FindStringSubmatch(ln); len(sm) == 3 {
			kind, id := sm[1], sm[2]
			endIdx := -1
			for j := i + 1; j < len(lines); j++ {
				jln := strings.TrimSuffix(lines[j], "\r")
				if em := mediaEndExactRE.FindStringSubmatch(jln); len(em) == 3 && em[1] == kind && em[2] == id {
					endIdx = j
					break
				}
			}
			if endIdx > i {
				i = endIdx
				continue
			}
		}
		if strings.Contains(ln, "<!-- yunge-failed-img:start:") {
			cleaned := failedImgInlineSpanRE.ReplaceAllStringFunc(ln, func(match string) string {
				m := failedImgInlineSpanRE.FindStringSubmatch(match)
				if len(m) == 4 && m[1] == m[3] {
					return ""
				}
				return match
			})
			out = append(out, cleaned)
			continue
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}
