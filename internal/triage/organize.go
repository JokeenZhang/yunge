package triage

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

// OrganizeMatchResult aggregates actions across all matching enabled organize rules.
type OrganizeMatchResult struct {
	RuleIDs       []string `json:"rule_ids"`
	RuleNames     []string `json:"rule_names"`
	AddTags       []string `json:"add_tags,omitempty"`
	CollectionIDs []string `json:"collection_ids,omitempty"`
	MarkStarred   bool     `json:"mark_starred,omitempty"`
}

// OrganizeRescanSample describes one article that would receive or received additive organization.
type OrganizeRescanSample struct {
	ArticleID     string   `json:"article_id"`
	Title         string   `json:"title"`
	SiteHost      string   `json:"site_host"`
	RuleNames     []string `json:"rule_names,omitempty"`
	AddTags       []string `json:"add_tags,omitempty"`
	CollectionIDs []string `json:"collection_ids,omitempty"`
	MarkStarred   bool     `json:"mark_starred,omitempty"`
}

// OrganizeRescanResult summarizes an auto-organization dry-run or apply rescan.
type OrganizeRescanResult struct {
	DryRun           bool                   `json:"dry_run"`
	Scanned          int                    `json:"scanned"`
	Matched          int                    `json:"matched"`
	Changed          int                    `json:"changed"`
	TagsAdded        int                    `json:"tags_added"`
	CollectionsAdded int                    `json:"collections_added"`
	StarredCount     int                    `json:"starred_count"`
	Samples          []OrganizeRescanSample `json:"samples,omitempty"`
}

// SyncOrganizeRulesFromDB loads all organize rules from meta.sqlite, fills portable collection_name,
// and writes vault/organize_rules.json.
func SyncOrganizeRulesFromDB(ctx context.Context, metaDB *meta.DB, vaultDir string) error {
	rules, err := metaDB.ListOrganizeRules(ctx)
	if err != nil {
		return fmt.Errorf("list organize rules: %w", err)
	}
	if len(rules) > 0 {
		cols, cErr := metaDB.ListCollections(ctx)
		if cErr != nil {
			return fmt.Errorf("list collections for organize sync: %w", cErr)
		}
		nameByID := make(map[string]string, len(cols))
		for _, c := range cols {
			nameByID[c.ID] = c.Name
		}
		for i := range rules {
			if rules[i].CollectionID != "" {
				rules[i].CollectionName = nameByID[rules[i].CollectionID]
			} else {
				rules[i].CollectionName = ""
			}
		}
	}
	if err := vault.SyncOrganizeRules(vaultDir, rules); err != nil {
		return fmt.Errorf("write organize_rules.json: %w", err)
	}
	return nil
}

// ValidateOrganizeRule checks metadata, conditions, and requires at least one action.
func ValidateOrganizeRule(r meta.OrganizeRule) error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("rule name is required")
	}
	if err := validateConditions(r.ScopeHost, r.MatchMode, r.Conditions); err != nil {
		return err
	}
	hasTag := false
	for _, t := range r.AddTags {
		if strings.TrimSpace(t) != "" {
			hasTag = true
			break
		}
	}
	hasCol := strings.TrimSpace(r.CollectionID) != ""
	if !hasTag && !hasCol && !r.MarkStarred {
		return fmt.Errorf("at least one action is required (add_tags, collection_id, or mark_starred)")
	}
	return nil
}

// EvaluateOrganize evaluates all enabled rules in priority order and merges every matching action.
func EvaluateOrganize(rules []meta.OrganizeRule, in Input) (OrganizeMatchResult, bool) {
	host := strings.ToLower(strings.TrimSpace(in.Host))
	if host == "" && in.URL != "" {
		if u, err := url.Parse(in.URL); err == nil {
			host = strings.ToLower(u.Hostname())
		}
	}
	var out OrganizeMatchResult
	tagSeen := make(map[string]struct{})
	colSeen := make(map[string]struct{})
	matchedAny := false

	for _, r := range rules {
		if !r.Enabled || len(r.Conditions) == 0 {
			continue
		}
		if !hostMatchesScope(host, r.ScopeHost) {
			continue
		}
		synth := meta.TriageRule{
			MatchMode:  r.MatchMode,
			Conditions: r.Conditions,
		}
		if !matchRuleConditions(synth, in) {
			continue
		}
		matchedAny = true
		out.RuleIDs = append(out.RuleIDs, r.ID)
		out.RuleNames = append(out.RuleNames, r.Name)
		for _, rawTag := range r.AddTags {
			clean := strings.TrimSpace(rawTag)
			if clean == "" {
				continue
			}
			key := strings.ToLower(clean)
			if _, dup := tagSeen[key]; !dup {
				tagSeen[key] = struct{}{}
				out.AddTags = append(out.AddTags, clean)
			}
		}
		if cid := strings.TrimSpace(r.CollectionID); cid != "" {
			if _, dup := colSeen[cid]; !dup {
				colSeen[cid] = struct{}{}
				out.CollectionIDs = append(out.CollectionIDs, cid)
			}
		}
		if r.MarkStarred {
			out.MarkStarred = true
		}
	}
	return out, matchedAny
}

// RescanOrganizeLibrary applies enabled auto-organization rules additively to normal-triaged articles.
// Existing tags, collections, and stars are never removed.
func RescanOrganizeLibrary(ctx context.Context, metaDB *meta.DB, vaultDir string, dryRun bool, logger *slog.Logger) (OrganizeRescanResult, error) {
	if logger == nil {
		logger = slog.Default()
	}
	rules, err := metaDB.ListOrganizeRules(ctx)
	if err != nil {
		return OrganizeRescanResult{DryRun: dryRun}, fmt.Errorf("list organize rules: %w", err)
	}
	cols, err := metaDB.ListCollections(ctx)
	if err != nil {
		return OrganizeRescanResult{DryRun: dryRun}, fmt.Errorf("list collections: %w", err)
	}
	validCols := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		validCols[c.ID] = struct{}{}
	}
	articles, err := metaDB.ListAllArticlesForOrganize(ctx)
	if err != nil {
		return OrganizeRescanResult{DryRun: dryRun}, fmt.Errorf("list articles for organize: %w", err)
	}

	const maxSamples = 30
	res := OrganizeRescanResult{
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
				logger.Warn("organize rescan: read article.md failed, falling back to excerpt", "article_id", art.ID, "err", rErr)
				body = art.Excerpt
			} else {
				body = vault.StripFrontmatter(string(rawMD))
			}
		} else {
			body = art.Excerpt
		}

		match, matched := EvaluateOrganize(rules, Input{
			URL:       art.CanonicalURL,
			Host:      art.SiteHost,
			Title:     art.Title,
			Excerpt:   art.Excerpt,
			Body:      body,
			Author:    art.Author,
			WordCount: art.WordCount,
		})
		if !matched {
			continue
		}
		res.Matched++

		curTags := make(map[string]struct{}, len(art.Tags))
		for _, t := range art.Tags {
			curTags[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
		}
		var newTags []string
		for _, t := range match.AddTags {
			if _, exists := curTags[strings.ToLower(t)]; !exists {
				newTags = append(newTags, t)
			}
		}

		curCols := make(map[string]struct{}, len(art.CollectionIDs))
		for _, cid := range art.CollectionIDs {
			curCols[cid] = struct{}{}
		}
		var newCols []string
		for _, cid := range match.CollectionIDs {
			if _, valid := validCols[cid]; !valid {
				continue
			}
			if _, exists := curCols[cid]; !exists {
				newCols = append(newCols, cid)
			}
		}

		addStar := match.MarkStarred && !art.IsStarred
		if len(newTags) == 0 && len(newCols) == 0 && !addStar {
			continue
		}

		if !dryRun {
			updated := art
			if len(newTags) > 0 || len(newCols) > 0 {
				var mErr error
				updated, mErr = metaDB.MutateArticleRelations(ctx, art.ID, meta.ArticleRelationDelta{
					AddTags:          newTags,
					AddCollectionIDs: newCols,
				})
				if mErr != nil {
					logger.Warn("organize rescan: mutate relations failed", "article_id", art.ID, "err", mErr)
					continue
				}
			}
			if addStar {
				starTrue := true
				var uErr error
				starUpdated, uErr := metaDB.UpdateArticle(ctx, art.ID, meta.ArticlePatch{IsStarred: &starTrue})
				if uErr != nil {
					logger.Warn("organize rescan: star article failed", "article_id", art.ID, "err", uErr)
					if len(newTags) > 0 || len(newCols) > 0 {
						if _, sErr := vault.SyncArticleMetaWithDB(ctx, vaultDir, metaDB, updated); sErr != nil {
							logger.Warn("organize rescan: sync meta.json after partial update failed", "article_id", art.ID, "err", sErr)
						}
					}
					continue
				}
				updated = starUpdated
			}
			if _, sErr := vault.SyncArticleMetaWithDB(ctx, vaultDir, metaDB, updated); sErr != nil {
				logger.Warn("organize rescan: sync meta.json failed", "article_id", art.ID, "err", sErr)
			}
		}

		res.Changed++
		res.TagsAdded += len(newTags)
		res.CollectionsAdded += len(newCols)
		if addStar {
			res.StarredCount++
		}
		if len(res.Samples) < maxSamples {
			res.Samples = append(res.Samples, OrganizeRescanSample{
				ArticleID:     art.ID,
				Title:         art.Title,
				SiteHost:      art.SiteHost,
				RuleNames:     match.RuleNames,
				AddTags:       newTags,
				CollectionIDs: newCols,
				MarkStarred:   addStar,
			})
		}
	}

	logger.Info("organize rescan finished",
		"dry_run", dryRun,
		"scanned", res.Scanned,
		"matched", res.Matched,
		"changed", res.Changed,
		"tags_added", res.TagsAdded,
		"collections_added", res.CollectionsAdded,
		"starred_count", res.StarredCount,
	)
	return res, nil
}
