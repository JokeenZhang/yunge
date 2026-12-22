package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/vault"
)

const (
	resourceSitesURI         = "yunge://sites"
	resourceArticleURIPrefix = "yunge://articles/"
)

var safeArticleIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *Server) listResources() []map[string]any {
	return []map[string]any{
		{
			"uri":         resourceSitesURI,
			"name":        "Tracked Sites",
			"description": "JSON list of all tracked bloggers/sites and adhoc hosts in Yunge.",
			"mimeType":    "application/json",
		},
	}
}

func (s *Server) listResourceTemplates() []map[string]any {
	return []map[string]any{
		{
			"uriTemplate": "yunge://articles/{id}",
			"name":        "Archived Article",
			"description": "Offline Markdown content for an archived Yunge article.",
			"mimeType":    "text/markdown",
		},
	}
}

func (s *Server) handleResourceRead(ctx context.Context, id json.RawMessage, rawParams json.RawMessage) *Response {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || strings.TrimSpace(params.URI) == "" {
		return errorResponse(id, errCodeInvalidParams, "uri is required")
	}
	uri := strings.TrimSpace(params.URI)

	switch {
	case uri == resourceSitesURI:
		sites, err := s.metaDB.ListSites(ctx, "")
		if err != nil {
			s.logger.Error("mcp resource read sites failed", "err", err)
			return errorResponse(id, errCodeInternalError, "failed to list sites")
		}
		if sites == nil {
			sites = []meta.Site{}
		}
		b, err := json.Marshal(sites)
		if err != nil {
			return errorResponse(id, errCodeInternalError, "failed to encode sites")
		}
		return okResponse(id, map[string]any{
			"contents": []map[string]any{
				{
					"uri":      uri,
					"mimeType": "application/json",
					"text":     string(b),
				},
			},
		})

	case strings.HasPrefix(uri, resourceArticleURIPrefix):
		artID := strings.TrimPrefix(uri, resourceArticleURIPrefix)
		if !safeArticleIDRE.MatchString(artID) {
			return errorResponse(id, errCodeInvalidParams, "invalid article id in resource URI")
		}
		art, err := s.metaDB.GetArticle(ctx, artID)
		if errors.Is(err, meta.ErrNotFound) {
			return errorResponse(id, errCodeResourceNotFound, "article not found")
		}
		if err != nil {
			s.logger.Error("mcp resource read article failed", "article_id", artID, "err", err)
			return errorResponse(id, errCodeInternalError, "failed to load article")
		}
		if art.VaultRelPath == "" {
			return errorResponse(id, errCodeResourceNotFound, "article content not yet archived")
		}
		mdBytes, err := vault.ReadArticleFile(s.vaultDir, art.VaultRelPath, "article.md")
		if err != nil {
			s.logger.Warn("mcp resource read article.md failed", "article_id", artID, "err", err)
			return errorResponse(id, errCodeResourceNotFound, "article markdown unavailable")
		}
		return okResponse(id, map[string]any{
			"contents": []map[string]any{
				{
					"uri":      uri,
					"mimeType": "text/markdown",
					"text":     string(mdBytes),
				},
			},
		})

	default:
		return errorResponse(id, errCodeResourceNotFound, "unknown resource URI")
	}
}
