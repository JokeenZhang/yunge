package diff

import (
	"strings"
)

// InlineSpan represents a segment of characters inside a modified line.
type InlineSpan struct {
	Text string `json:"text"`
	Kind string `json:"kind"`
}

// SideRow represents one aligned row in a side-by-side diff view.
type SideRow struct {
	Kind           string       `json:"kind"`
	HunkIndex      int          `json:"hunk_index"`
	OldLine        int          `json:"old_line,omitempty"`
	NewLine        int          `json:"new_line,omitempty"`
	OldText        string       `json:"old_text,omitempty"`
	NewText        string       `json:"new_text,omitempty"`
	OldSpans       []InlineSpan `json:"old_spans,omitempty"`
	NewSpans       []InlineSpan `json:"new_spans,omitempty"`
	CollapsedCount int          `json:"collapsed_count,omitempty"`
	CollapsedRows  []SideRow    `json:"collapsed_rows,omitempty"`
}

// UnifiedLine represents one line in a unified diff view.
type UnifiedLine struct {
	Kind           string        `json:"kind"`
	HunkIndex      int           `json:"hunk_index"`
	OldLine        int           `json:"old_line,omitempty"`
	NewLine        int           `json:"new_line,omitempty"`
	Text           string        `json:"text,omitempty"`
	Spans          []InlineSpan  `json:"spans,omitempty"`
	CollapsedCount int           `json:"collapsed_count,omitempty"`
	CollapsedLines []UnifiedLine `json:"collapsed_lines,omitempty"`
}

// Result contains summary counts and aligned diff structures for both views.
type Result struct {
	AddedLines   int           `json:"added_lines"`
	RemovedLines int           `json:"removed_lines"`
	ChangedHunks int           `json:"changed_hunks"`
	SideRows     []SideRow     `json:"side_rows"`
	UnifiedLines []UnifiedLine `json:"unified_lines"`
}

// Options controls diff comparison and context collapsing.
type Options struct {
	ContextLines     int
	IgnoreWhitespace bool
}

// Diff row and span kind constants.
const (
	KindEqual    = "equal"
	KindModify   = "modify"
	KindDelete   = "delete"
	KindInsert   = "insert"
	KindCollapse = "collapse"
)

type editOp struct {
	kind    string
	oldText string
	text    string
	oldN    int
	newN    int
}

const (
	maxMyersD         = 600
	maxInlineRunes    = 2000
	maxInlineCellsLCS = 250000
	maxInlinePairs    = 1000
)

// LineStats returns the count of added and removed lines between oldText and newText.
func LineStats(oldText, newText string) (added, removed int) {
	a := splitLines(oldText)
	b := splitLines(newText)
	ops := myersDiffLines(a, b, false)
	for _, op := range ops {
		switch op.kind {
		case "insert":
			added++
		case "delete":
			removed++
		}
	}
	return added, removed
}

// Compare computes side-by-side and unified diffs with inline rune-level highlights
// and collapsible unchanged context blocks.
func Compare(oldText, newText string, opts Options) Result {
	ctxLines := opts.ContextLines
	if ctxLines <= 0 {
		ctxLines = 3
	}
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	ops := myersDiffLines(oldLines, newLines, opts.IgnoreWhitespace)

	var res Result
	var rawSide []SideRow
	var rawUnified []UnifiedLine

	hunkIdx := 0
	for i := 0; i < len(ops); {
		if ops[i].kind == KindEqual {
			rawSide = append(rawSide, SideRow{
				Kind:    KindEqual,
				OldLine: ops[i].oldN,
				NewLine: ops[i].newN,
				OldText: ops[i].oldText,
				NewText: ops[i].text,
			})
			rawUnified = append(rawUnified, UnifiedLine{
				Kind:    KindEqual,
				OldLine: ops[i].oldN,
				NewLine: ops[i].newN,
				Text:    ops[i].text,
			})
			i++
			continue
		}

		// Group contiguous delete/insert runs into a single change hunk.
		hunkIdx++
		var dels, inss []editOp
		for i < len(ops) && ops[i].kind != "equal" {
			if ops[i].kind == "delete" {
				dels = append(dels, ops[i])
				res.RemovedLines++
			} else {
				inss = append(inss, ops[i])
				res.AddedLines++
			}
			i++
		}

		pairCount := len(dels)
		if len(inss) < pairCount {
			pairCount = len(inss)
		}
		type spanPair struct {
			oldSpans []InlineSpan
			newSpans []InlineSpan
		}
		cachedSpans := make([]spanPair, pairCount)
		inlineBudget := pairCount
		if inlineBudget > maxInlinePairs {
			inlineBudget = maxInlinePairs
		}
		for p := 0; p < inlineBudget; p++ {
			os, ns := inlineDiff(dels[p].text, inss[p].text)
			cachedSpans[p] = spanPair{oldSpans: os, newSpans: ns}
		}
		for p := 0; p < pairCount; p++ {
			rawSide = append(rawSide, SideRow{
				Kind:      "modify",
				HunkIndex: hunkIdx,
				OldLine:   dels[p].oldN,
				NewLine:   inss[p].newN,
				OldText:   dels[p].text,
				NewText:   inss[p].text,
				OldSpans:  cachedSpans[p].oldSpans,
				NewSpans:  cachedSpans[p].newSpans,
			})
		}
		for p := pairCount; p < len(dels); p++ {
			rawSide = append(rawSide, SideRow{
				Kind:      "delete",
				HunkIndex: hunkIdx,
				OldLine:   dels[p].oldN,
				OldText:   dels[p].text,
			})
		}
		for p := pairCount; p < len(inss); p++ {
			rawSide = append(rawSide, SideRow{
				Kind:      "insert",
				HunkIndex: hunkIdx,
				NewLine:   inss[p].newN,
				NewText:   inss[p].text,
			})
		}

		for p := 0; p < len(dels); p++ {
			var spans []InlineSpan
			if p < pairCount {
				spans = cachedSpans[p].oldSpans
			}
			rawUnified = append(rawUnified, UnifiedLine{
				Kind:      "delete",
				HunkIndex: hunkIdx,
				OldLine:   dels[p].oldN,
				Text:      dels[p].text,
				Spans:     spans,
			})
		}
		for p := 0; p < len(inss); p++ {
			var spans []InlineSpan
			if p < pairCount {
				spans = cachedSpans[p].newSpans
			}
			rawUnified = append(rawUnified, UnifiedLine{
				Kind:      "insert",
				HunkIndex: hunkIdx,
				NewLine:   inss[p].newN,
				Text:      inss[p].text,
				Spans:     spans,
			})
		}
	}

	res.ChangedHunks = hunkIdx
	if res.ChangedHunks == 0 {
		return res
	}
	res.SideRows = collapseSideRows(rawSide, ctxLines)
	res.UnifiedLines = collapseUnifiedLines(rawUnified, ctxLines)
	return res
}

func collapseEqualRuns[T any](items []T, ctxLines int, isEqual func(T) bool, makeCollapse func([]T) T) []T {
	if len(items) == 0 {
		return nil
	}
	var out []T
	for i := 0; i < len(items); {
		if !isEqual(items[i]) {
			out = append(out, items[i])
			i++
			continue
		}
		j := i
		for j < len(items) && isEqual(items[j]) {
			j++
		}
		run := items[i:j]
		lead := ctxLines
		trail := ctxLines
		if i == 0 {
			lead = 0
		}
		if j == len(items) {
			trail = 0
		}
		if len(run) <= lead+trail+1 {
			out = append(out, run...)
		} else {
			out = append(out, run[:lead]...)
			hidden := make([]T, len(run)-lead-trail)
			copy(hidden, run[lead:len(run)-trail])
			out = append(out, makeCollapse(hidden))
			out = append(out, run[len(run)-trail:]...)
		}
		i = j
	}
	return out
}

func collapseSideRows(rows []SideRow, ctxLines int) []SideRow {
	return collapseEqualRuns(
		rows,
		ctxLines,
		func(r SideRow) bool { return r.Kind == KindEqual },
		func(hidden []SideRow) SideRow {
			return SideRow{
				Kind:           KindCollapse,
				CollapsedCount: len(hidden),
				CollapsedRows:  hidden,
			}
		},
	)
}

func collapseUnifiedLines(lines []UnifiedLine, ctxLines int) []UnifiedLine {
	return collapseEqualRuns(
		lines,
		ctxLines,
		func(l UnifiedLine) bool { return l.Kind == KindEqual },
		func(hidden []UnifiedLine) UnifiedLine {
			return UnifiedLine{
				Kind:           KindCollapse,
				CollapsedCount: len(hidden),
				CollapsedLines: hidden,
			}
		},
	)
}

func splitLines(raw string) []string {
	if raw == "" {
		return nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	return strings.Split(norm, "\n")
}

func normalizeLineKey(s string, ignoreWS bool) string {
	if !ignoreWS {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

func myersDiffLines(oldLines, newLines []string, ignoreWS bool) []editOp {
	n := len(oldLines)
	m := len(newLines)
	if n == 0 && m == 0 {
		return nil
	}
	if n == 0 {
		out := make([]editOp, m)
		for j := 0; j < m; j++ {
			out[j] = editOp{kind: "insert", text: newLines[j], newN: j + 1}
		}
		return out
	}
	if m == 0 {
		out := make([]editOp, n)
		for i := 0; i < n; i++ {
			out[i] = editOp{kind: "delete", text: oldLines[i], oldN: i + 1}
		}
		return out
	}

	keysA := make([]string, n)
	for i := 0; i < n; i++ {
		keysA[i] = normalizeLineKey(oldLines[i], ignoreWS)
	}
	keysB := make([]string, m)
	for j := 0; j < m; j++ {
		keysB[j] = normalizeLineKey(newLines[j], ignoreWS)
	}

	maxD := n + m
	if maxD > maxMyersD {
		maxD = maxMyersD
	}
	offset := maxD
	v := make([]int, 2*maxD+1)
	var trace [][]int

	found := false
	finalD := 0
	for d := 0; d <= maxD; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[k-1+offset] < v[k+1+offset]) {
				x = v[k+1+offset]
			} else {
				x = v[k-1+offset] + 1
			}
			y := x - k
			for x < n && y < m && keysA[x] == keysB[y] {
				x++
				y++
			}
			v[k+offset] = x
			if x >= n && y >= m {
				found = true
				finalD = d
				break
			}
		}
		if found {
			break
		}
	}

	if !found {
		return fallbackPrefixSuffixDiff(oldLines, newLines, keysA, keysB)
	}

	// Backtrack through Myers trace to emit edit operations in forward order.
	var rev []editOp
	x, y := n, m
	for d := finalD; d > 0; d-- {
		prev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prev[k-1+offset] < prev[k+1+offset]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[prevK+offset]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, editOp{kind: KindEqual, oldText: oldLines[x], text: newLines[y], oldN: x + 1, newN: y + 1})
		}
		if x == prevX {
			y--
			rev = append(rev, editOp{kind: "insert", text: newLines[y], newN: y + 1})
		} else {
			x--
			rev = append(rev, editOp{kind: "delete", text: oldLines[x], oldN: x + 1})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, editOp{kind: KindEqual, oldText: oldLines[x], text: newLines[y], oldN: x + 1, newN: y + 1})
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func fallbackPrefixSuffixDiff(oldLines, newLines, keysA, keysB []string) []editOp {
	n, m := len(oldLines), len(newLines)
	pre := 0
	for pre < n && pre < m && keysA[pre] == keysB[pre] {
		pre++
	}
	suf := 0
	for suf < n-pre && suf < m-pre && keysA[n-1-suf] == keysB[m-1-suf] {
		suf++
	}
	out := make([]editOp, 0, n+m)
	for i := 0; i < pre; i++ {
		out = append(out, editOp{kind: KindEqual, oldText: oldLines[i], text: newLines[i], oldN: i + 1, newN: i + 1})
	}
	for i := pre; i < n-suf; i++ {
		out = append(out, editOp{kind: KindDelete, text: oldLines[i], oldN: i + 1})
	}
	for j := pre; j < m-suf; j++ {
		out = append(out, editOp{kind: KindInsert, text: newLines[j], newN: j + 1})
	}
	for k := 0; k < suf; k++ {
		oi := n - suf + k
		ni := m - suf + k
		out = append(out, editOp{kind: KindEqual, oldText: oldLines[oi], text: newLines[ni], oldN: oi + 1, newN: ni + 1})
	}
	return out
}

func inlineDiff(oldLine, newLine string) ([]InlineSpan, []InlineSpan) {
	if oldLine == newLine {
		return []InlineSpan{{Text: oldLine, Kind: "equal"}}, []InlineSpan{{Text: newLine, Kind: "equal"}}
	}
	ar := []rune(oldLine)
	br := []rune(newLine)
	if len(ar) > maxInlineRunes || len(br) > maxInlineRunes {
		return []InlineSpan{{Text: oldLine, Kind: "delete"}}, []InlineSpan{{Text: newLine, Kind: "insert"}}
	}

	pre := 0
	for pre < len(ar) && pre < len(br) && ar[pre] == br[pre] {
		pre++
	}
	suf := 0
	for suf < len(ar)-pre && suf < len(br)-pre && ar[len(ar)-1-suf] == br[len(br)-1-suf] {
		suf++
	}

	midA := ar[pre : len(ar)-suf]
	midB := br[pre : len(br)-suf]

	var oldSpans, newSpans []InlineSpan
	if pre > 0 {
		prefix := string(ar[:pre])
		oldSpans = appendSpan(oldSpans, prefix, "equal")
		newSpans = appendSpan(newSpans, prefix, "equal")
	}

	if len(midA)*len(midB) <= maxInlineCellsLCS && len(midA) > 0 && len(midB) > 0 {
		os, ns := runeLCSDiff(midA, midB)
		for _, sp := range os {
			oldSpans = appendSpan(oldSpans, sp.Text, sp.Kind)
		}
		for _, sp := range ns {
			newSpans = appendSpan(newSpans, sp.Text, sp.Kind)
		}
	} else {
		if len(midA) > 0 {
			oldSpans = appendSpan(oldSpans, string(midA), "delete")
		}
		if len(midB) > 0 {
			newSpans = appendSpan(newSpans, string(midB), "insert")
		}
	}

	if suf > 0 {
		suffix := string(ar[len(ar)-suf:])
		oldSpans = appendSpan(oldSpans, suffix, "equal")
		newSpans = appendSpan(newSpans, suffix, "equal")
	}
	return oldSpans, newSpans
}

func runeLCSDiff(a, b []rune) ([]InlineSpan, []InlineSpan) {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var oldSpans, newSpans []InlineSpan
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ch := string(a[i])
			oldSpans = appendSpan(oldSpans, ch, "equal")
			newSpans = appendSpan(newSpans, ch, "equal")
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			oldSpans = appendSpan(oldSpans, string(a[i]), "delete")
			i++
		} else {
			newSpans = appendSpan(newSpans, string(b[j]), "insert")
			j++
		}
	}
	if i < n {
		oldSpans = appendSpan(oldSpans, string(a[i:]), "delete")
	}
	if j < m {
		newSpans = appendSpan(newSpans, string(b[j:]), "insert")
	}
	return oldSpans, newSpans
}

func appendSpan(spans []InlineSpan, text, kind string) []InlineSpan {
	if text == "" {
		return spans
	}
	if n := len(spans); n > 0 && spans[n-1].Kind == kind {
		spans[n-1].Text += text
		return spans
	}
	return append(spans, InlineSpan{Text: text, Kind: kind})
}
