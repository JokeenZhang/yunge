package diff

import (
	"fmt"
	"strings"
	"testing"
)

func TestCompareSideAndUnifiedWithInlineSpans(t *testing.T) {
	oldText := "第一行不变\n这里有旧内容保留\n第三行删除\n第四行不变"
	newText := "第一行不变\n这里有新内容保留\n新增一行\n第四行不变"

	res := Compare(oldText, newText, Options{ContextLines: 3})
	if res.ChangedHunks != 1 {
		t.Fatalf("expected 1 hunk, got %d", res.ChangedHunks)
	}
	if res.AddedLines != 2 || res.RemovedLines != 2 {
		t.Fatalf("unexpected stats: +%d -%d", res.AddedLines, res.RemovedLines)
	}

	foundMod := false
	for _, row := range res.SideRows {
		if row.Kind == "modify" && row.OldLine == 2 && row.NewLine == 2 {
			foundMod = true
			hasDel, hasIns := false, false
			for _, sp := range row.OldSpans {
				if sp.Kind == "delete" && sp.Text == "旧" {
					hasDel = true
				}
			}
			for _, sp := range row.NewSpans {
				if sp.Kind == "insert" && sp.Text == "新" {
					hasIns = true
				}
			}
			if !hasDel || !hasIns {
				t.Fatalf("expected inline spans highlighting 旧->新, old=%+v new=%+v", row.OldSpans, row.NewSpans)
			}
		}
	}
	if !foundMod {
		t.Fatalf("expected modify row at line 2, got %+v", res.SideRows)
	}
}

func TestCompareCollapsesLongUnchangedRuns(t *testing.T) {
	var oldLines, newLines []string
	for i := 1; i <= 25; i++ {
		line := fmt.Sprintf("line %02d unchanged", i)
		oldLines = append(oldLines, line)
		if i == 13 {
			newLines = append(newLines, "line 13 CHANGED")
		} else {
			newLines = append(newLines, line)
		}
	}
	res := Compare(strings.Join(oldLines, "\n"), strings.Join(newLines, "\n"), Options{ContextLines: 2})
	collapsed := 0
	for _, r := range res.SideRows {
		if r.Kind == "collapse" {
			collapsed++
			if len(r.CollapsedRows) != r.CollapsedCount || r.CollapsedCount == 0 {
				t.Fatalf("invalid collapse row: %+v", r)
			}
		}
	}
	if collapsed != 2 {
		t.Fatalf("expected 2 collapsed runs (before and after hunk), got %d", collapsed)
	}
}

func TestCompareIgnoreWhitespaceAndStats(t *testing.T) {
	a := "hello   world\nline two"
	b := "hello world\nline two"
	resWS := Compare(a, b, Options{IgnoreWhitespace: true})
	if resWS.ChangedHunks != 0 {
		t.Fatalf("expected 0 hunks ignoring whitespace, got %+v", resWS)
	}
	add, rem := LineStats("a\nb\n", "a\nc\nd\n")
	if add != 2 || rem != 1 {
		t.Fatalf("unexpected LineStats: +%d -%d", add, rem)
	}
	ident := Compare("same", "same", Options{})
	if ident.ChangedHunks != 0 || ident.AddedLines != 0 || ident.RemovedLines != 0 || len(ident.SideRows) != 0 {
		t.Fatalf("expected empty diff rows for identical text, got %+v", ident)
	}
}

func TestCompareIgnoreWSKeepsOriginalSidesAndLargeFallback(t *testing.T) {
	// Equal row under IgnoreWhitespace must preserve original old vs new whitespace on each side.
	ws := Compare("alpha   beta\noldline", "alpha beta\nnewline", Options{IgnoreWhitespace: true})
	if len(ws.SideRows) == 0 || ws.SideRows[0].Kind != KindEqual {
		t.Fatalf("expected leading equal row, got %+v", ws.SideRows)
	}
	if ws.SideRows[0].OldText != "alpha   beta" || ws.SideRows[0].NewText != "alpha beta" {
		t.Fatalf("expected distinct OldText/NewText on ignore-ws equal row, got %+v", ws.SideRows[0])
	}

	// Edit distance > maxMyersD (600) exercises fallbackPrefixSuffixDiff and maxInlinePairs cap.
	var oldLines, newLines []string
	oldLines = append(oldLines, "HEADER")
	newLines = append(newLines, "HEADER")
	for i := 0; i < 1100; i++ {
		oldLines = append(oldLines, fmt.Sprintf("old line %d", i))
		newLines = append(newLines, fmt.Sprintf("new line %d", i))
	}
	oldLines = append(oldLines, "FOOTER")
	newLines = append(newLines, "FOOTER")

	big := Compare(strings.Join(oldLines, "\n"), strings.Join(newLines, "\n"), Options{ContextLines: 1})
	if big.ChangedHunks != 1 || big.AddedLines != 1100 || big.RemovedLines != 1100 {
		t.Fatalf("unexpected fallback diff summary: hunks=%d +%d -%d", big.ChangedHunks, big.AddedLines, big.RemovedLines)
	}
	modCount := 0
	noSpans := 0
	for _, r := range big.SideRows {
		if r.Kind == KindModify {
			modCount++
			if len(r.OldSpans) == 0 && len(r.NewSpans) == 0 {
				noSpans++
			}
		}
	}
	if modCount != 1100 || noSpans == 0 {
		t.Fatalf("expected 1100 modify rows with inline span cap applied, modCount=%d noSpans=%d", modCount, noSpans)
	}
}
