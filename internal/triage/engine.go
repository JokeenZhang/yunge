package triage

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

// Triage status and source constants shared across rule evaluation, pipeline, and rescanning.
const (
	StatusNormal   = "normal"
	StatusLowValue = "low_value"
	SourceAuto     = "auto"
	SourceManual   = "manual"
)

// SyncTriageRulesFromDB loads all triage rules from meta.sqlite and persists vault/triage_rules.json.
func SyncTriageRulesFromDB(ctx context.Context, metaDB *meta.DB, vaultDir string) error {
	rules, err := metaDB.ListTriageRules(ctx)
	if err != nil {
		return fmt.Errorf("list triage rules: %w", err)
	}
	if err := vault.SyncTriageRules(vaultDir, rules); err != nil {
		return fmt.Errorf("write triage_rules.json: %w", err)
	}
	return nil
}

// Input carries article attributes evaluated against triage rules.
type Input struct {
	URL       string
	Host      string
	Title     string
	Excerpt   string
	Body      string
	Author    string
	WordCount int
}

// MatchResult describes the winning triage rule hit for an article.
type MatchResult struct {
	RuleID   string
	RuleName string
	Category string
	Reason   string
	Action   string
}

// RescanSample summarizes a single article whose triage status matched or changed during rescan.
type RescanSample struct {
	ArticleID  string `json:"article_id"`
	Title      string `json:"title"`
	SiteHost   string `json:"site_host"`
	FromStatus string `json:"from_status"`
	ToStatus   string `json:"to_status"`
	Reason     string `json:"reason"`
	RuleName   string `json:"rule_name,omitempty"`
}

// RescanResult summarizes a library-wide triage dry-run or apply rescan.
type RescanResult struct {
	DryRun         bool           `json:"dry_run"`
	Scanned        int            `json:"scanned"`
	Matched        int            `json:"matched"`
	Changed        int            `json:"changed"`
	NewlyLowValue  int            `json:"newly_low_value"`
	RestoredNormal int            `json:"restored_normal"`
	Samples        []RescanSample `json:"samples,omitempty"`
}

// ValidateRule checks rule metadata, condition fields/operators, and regex syntax.
func ValidateRule(r meta.TriageRule) error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("rule name is required")
	}
	if r.Action != "" && r.Action != "mark_low_value" {
		return fmt.Errorf("unsupported action %q", r.Action)
	}
	return validateConditions(r.ScopeHost, r.MatchMode, r.Conditions)
}

func validateConditions(scopeHost, matchMode string, conds []meta.TriageCondition) error {
	if scope := strings.TrimSpace(scopeHost); scope != "" {
		if strings.Contains(scope, "://") || strings.ContainsAny(scope, "/ \t?#") {
			return fmt.Errorf("scope_host must be a bare hostname such as example.com")
		}
	}
	if matchMode != "" && matchMode != "any" && matchMode != "all" {
		return fmt.Errorf("invalid match_mode %q (expected any or all)", matchMode)
	}
	if len(conds) == 0 {
		return fmt.Errorf("at least one condition is required")
	}
	for i, c := range conds {
		field := strings.ToLower(strings.TrimSpace(c.Field))
		op := strings.ToLower(strings.TrimSpace(c.Operator))
		val := strings.TrimSpace(c.Value)
		if val == "" {
			return fmt.Errorf("condition #%d value cannot be empty", i+1)
		}
		switch field {
		case "word_count":
			if op != "lt" && op != "gt" {
				return fmt.Errorf("condition #%d word_count only supports lt or gt", i+1)
			}
			if _, err := strconv.Atoi(val); err != nil {
				return fmt.Errorf("condition #%d word_count value must be an integer", i+1)
			}
		case "url", "title", "excerpt", "body", "author":
			switch op {
			case "contains", "prefix":
			case "regex":
				if _, err := compileCaseInsensitive(val); err != nil {
					return fmt.Errorf("condition #%d invalid regex: %w", i+1, err)
				}
			default:
				return fmt.Errorf("condition #%d unsupported operator %q for field %q", i+1, c.Operator, c.Field)
			}
		default:
			return fmt.Errorf("condition #%d unsupported field %q", i+1, c.Field)
		}
	}
	return nil
}

// Evaluate tests enabled rules in priority order and returns the first match.
func Evaluate(rules []meta.TriageRule, in Input) (MatchResult, bool) {
	host := strings.ToLower(strings.TrimSpace(in.Host))
	if host == "" && in.URL != "" {
		if u, err := url.Parse(in.URL); err == nil {
			host = strings.ToLower(u.Hostname())
		}
	}
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if len(r.Conditions) == 0 {
			continue
		}
		if !hostMatchesScope(host, r.ScopeHost) {
			continue
		}
		if matchRuleConditions(r, in) {
			reason := strings.TrimSpace(r.Category)
			if reason == "" || reason == "custom" {
				reason = strings.TrimSpace(r.Name)
			}
			action := r.Action
			if action == "" {
				action = "mark_low_value"
			}
			return MatchResult{
				RuleID:   r.ID,
				RuleName: r.Name,
				Category: r.Category,
				Reason:   reason,
				Action:   action,
			}, true
		}
	}
	return MatchResult{}, false
}

// ReasonLabel maps stored triage_reason codes to human-readable Chinese labels.
func ReasonLabel(reason string) string {
	switch strings.TrimSpace(reason) {
	case "":
		return ""
	case "sponsored":
		return "商单推广"
	case "about_page":
		return "关于/自我介绍"
	case "manual":
		return "手动标记"
	default:
		return strings.TrimSpace(reason)
	}
}

// RescanLibrary evaluates all enabled triage rules against non-manually-locked articles.
func RescanLibrary(ctx context.Context, metaDB *meta.DB, vaultDir string, dryRun bool, logger *slog.Logger) (RescanResult, error) {
	if logger == nil {
		logger = slog.Default()
	}
	rules, err := metaDB.ListTriageRules(ctx)
	if err != nil {
		return RescanResult{DryRun: dryRun}, fmt.Errorf("list triage rules: %w", err)
	}
	articles, err := metaDB.ListAllArticlesForTriage(ctx)
	if err != nil {
		return RescanResult{DryRun: dryRun}, fmt.Errorf("list articles for triage: %w", err)
	}

	const maxSamples = 30
	res := RescanResult{
		DryRun:  dryRun,
		Scanned: len(articles),
	}

	for _, art := range articles {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		body := ""
		if art.VaultRelPath != "" {
			rawMD, rErr := vault.ReadArticleFile(vaultDir, art.VaultRelPath, "article.md")
			if rErr != nil {
				logger.Warn("triage rescan: read article.md failed, falling back to excerpt", "article_id", art.ID, "err", rErr)
				body = art.Excerpt
			} else {
				body = vault.StripFrontmatter(string(rawMD))
			}
		} else {
			body = art.Excerpt
		}

		match, matched := Evaluate(rules, Input{
			URL:       art.CanonicalURL,
			Host:      art.SiteHost,
			Title:     art.Title,
			Excerpt:   art.Excerpt,
			Body:      body,
			Author:    art.Author,
			WordCount: art.WordCount,
		})

		targetStatus := "normal"
		targetReason := ""
		targetSource := ""
		ruleName := ""
		if matched {
			targetStatus = "low_value"
			targetReason = match.Reason
			targetSource = "auto"
			ruleName = match.RuleName
			res.Matched++
		}

		prevStatus := art.TriageStatus
		if prevStatus == "" {
			prevStatus = "normal"
		}
		changed := prevStatus != targetStatus || art.TriageReason != targetReason || art.TriageSource != targetSource
		if !changed {
			continue
		}

		if !dryRun {
			updated, applied, uErr := metaDB.UpdateArticleTriageIfNotManual(ctx, art.ID, targetStatus, targetReason, targetSource)
			if uErr != nil {
				logger.Warn("triage rescan: update article failed", "article_id", art.ID, "err", uErr)
				continue
			}
			if !applied {
				continue
			}
			if _, sErr := vault.SyncArticleMetaWithDB(ctx, vaultDir, metaDB, updated); sErr != nil {
				logger.Warn("triage rescan: sync meta.json failed", "article_id", art.ID, "err", sErr)
			}
		}

		res.Changed++
		if prevStatus != StatusLowValue && targetStatus == StatusLowValue {
			res.NewlyLowValue++
		} else if prevStatus == StatusLowValue && targetStatus == StatusNormal {
			res.RestoredNormal++
		}

		if len(res.Samples) < maxSamples {
			res.Samples = append(res.Samples, RescanSample{
				ArticleID:  art.ID,
				Title:      art.Title,
				SiteHost:   art.SiteHost,
				FromStatus: prevStatus,
				ToStatus:   targetStatus,
				Reason:     targetReason,
				RuleName:   ruleName,
			})
		}
	}

	logger.Info("triage rescan finished",
		"dry_run", dryRun,
		"scanned", res.Scanned,
		"matched", res.Matched,
		"changed", res.Changed,
		"newly_low_value", res.NewlyLowValue,
		"restored_normal", res.RestoredNormal,
	)
	return res, nil
}

func hostMatchesScope(host, scope string) bool {
	s := strings.ToLower(strings.TrimSpace(scope))
	if s == "" {
		return true
	}
	if host == "" {
		return false
	}
	return host == s || strings.HasSuffix(host, "."+s)
}

func matchRuleConditions(r meta.TriageRule, in Input) bool {
	mode := r.MatchMode
	if mode == "" {
		mode = "any"
	}
	if mode == "all" {
		for _, c := range r.Conditions {
			if !evalCondition(c, in) {
				return false
			}
		}
		return true
	}
	for _, c := range r.Conditions {
		if evalCondition(c, in) {
			return true
		}
	}
	return false
}

func evalCondition(c meta.TriageCondition, in Input) bool {
	field := strings.ToLower(strings.TrimSpace(c.Field))
	op := strings.ToLower(strings.TrimSpace(c.Operator))
	val := strings.TrimSpace(c.Value)
	if val == "" {
		return false
	}

	if field == "word_count" {
		threshold, err := strconv.Atoi(val)
		if err != nil {
			return false
		}
		switch op {
		case "lt":
			return in.WordCount < threshold
		case "gt":
			return in.WordCount > threshold
		default:
			return false
		}
	}

	var target string
	switch field {
	case "url":
		target = in.URL
	case "title":
		target = in.Title
	case "excerpt":
		target = in.Excerpt
	case "body":
		target = in.Body
	case "author":
		target = in.Author
	default:
		return false
	}

	switch op {
	case "contains":
		return strings.Contains(strings.ToLower(target), strings.ToLower(val))
	case "prefix":
		lowerVal := strings.ToLower(val)
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(target)), lowerVal) {
			return true
		}
		if field == "url" {
			if u, err := url.Parse(strings.TrimSpace(target)); err == nil {
				return strings.HasPrefix(strings.ToLower(u.Path), lowerVal)
			}
		}
		return false
	case "regex":
		re, err := compileCaseInsensitive(val)
		if err != nil {
			return false
		}
		return re.MatchString(target)
	default:
		return false
	}
}

func compileCaseInsensitive(pattern string) (*regexp.Regexp, error) {
	if !strings.HasPrefix(pattern, "(?") {
		pattern = "(?i)" + pattern
	}
	return regexp.Compile(pattern)
}
