package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/yunge-org/yunge/internal/capture"
	"github.com/yunge-org/yunge/internal/connectors"
	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/logging"
	"github.com/yunge-org/yunge/internal/vault"
)

const maxBatchResolveURLs = 100

// ResolveResult represents the archive lookup outcome for a single external URL.
type ResolveResult struct {
	URL          string `json:"url"`
	CanonicalURL string `json:"canonical_url,omitempty"`
	Archived     bool   `json:"archived"`
	ArticleID    string `json:"article_id,omitempty"`
	ShortID      string `json:"short_id,omitempty"`
	Title        string `json:"title,omitempty"`
	ArchivedAt   string `json:"archived_at,omitempty"`
	ArticlePath  string `json:"article_path,omitempty"`
	ArticleURL   string `json:"article_url,omitempty"`
	GoURL        string `json:"go_url,omitempty"`
}

func (h *Handler) effectiveBaseURL(r *http.Request) string {
	if h.publicBaseURL != "" {
		return h.publicBaseURL
	}
	if r == nil || r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); strings.EqualFold(xf, "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func urlHashVariants(raw string) (canon string, hashes []string, err error) {
	c, _, err := capture.CanonicalizeURL(raw)
	if err != nil {
		return "", nil, err
	}
	hashes = []string{capture.URLHash(c)}
	alt := ""
	if u, pErr := url.Parse(c); pErr == nil {
		if strings.HasSuffix(u.Path, "/") && u.Path != "/" {
			u.Path = strings.TrimRight(u.Path, "/")
			alt = u.String()
		} else if u.Path != "" && !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
			alt = u.String()
		}
	}
	if alt != "" && alt != c {
		altHash := capture.URLHash(alt)
		if altHash != hashes[0] {
			hashes = append(hashes, altHash)
		}
	}
	return c, hashes, nil
}

func (h *Handler) resolveURLBatch(ctx context.Context, baseURL string, urls []string) ([]ResolveResult, error) {
	type entry struct {
		raw    string
		canon  string
		hashes []string
	}
	entries := make([]entry, 0, len(urls))
	allHashes := make([]string, 0, len(urls)*2)
	seenHash := make(map[string]struct{}, len(urls)*2)

	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		canon, hashes, err := urlHashVariants(trimmed)
		if err != nil {
			entries = append(entries, entry{raw: trimmed})
			continue
		}
		entries = append(entries, entry{raw: trimmed, canon: canon, hashes: hashes})
		for _, hsh := range hashes {
			if _, ok := seenHash[hsh]; !ok {
				seenHash[hsh] = struct{}{}
				allHashes = append(allHashes, hsh)
			}
		}
	}

	found, err := h.metaDB.LookupArticleLinksByURLHashes(ctx, allHashes)
	if err != nil {
		h.logger.Error("resolve url lookup failed", "count", len(allHashes), "err", err)
		return nil, err
	}

	out := make([]ResolveResult, 0, len(entries))
	for _, ent := range entries {
		res := ResolveResult{
			URL:          ent.raw,
			CanonicalURL: ent.canon,
		}
		if ent.raw != "" && ent.canon != "" {
			res.GoURL = baseURL + "/go?url=" + url.QueryEscape(ent.raw)
		}
		for _, hsh := range ent.hashes {
			if target, ok := found[hsh]; ok {
				pubID := target.ShortID
				if pubID == "" {
					pubID = target.ID
				}
				res.Archived = true
				res.ArticleID = target.ID
				res.ShortID = target.ShortID
				res.Title = target.Title
				res.ArticlePath = "/articles/" + pubID
				res.ArticleURL = baseURL + res.ArticlePath
				res.GoURL = baseURL + "/go/" + pubID
				if art, aErr := h.metaDB.GetArticle(ctx, target.ID); aErr == nil {
					res.ArchivedAt = art.ArchivedAt
				}
				break
			}
		}
		out = append(out, res)
	}
	return out, nil
}

// ResolveURL handles GET /api/v1/resolve?url=... returning archive status and canonical jump links.
func (h *Handler) ResolveURL(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		writeError(w, http.StatusBadRequest, "url query parameter is required")
		return
	}
	if _, _, err := capture.CanonicalizeURL(rawURL); err != nil {
		writeError(w, http.StatusBadRequest, "invalid http/https url")
		return
	}
	results, err := h.resolveURLBatch(r.Context(), h.effectiveBaseURL(r), []string{rawURL})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve url")
		return
	}
	writeJSON(w, http.StatusOK, results[0])
}

// BatchResolveURLs handles POST /api/v1/resolve accepting up to 100 URLs in one lookup.
func (h *Handler) BatchResolveURLs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URLs []string `json:"urls"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.URLs) > maxBatchResolveURLs {
		writeError(w, http.StatusBadRequest, "maximum 100 urls per request")
		return
	}
	items, err := h.resolveURLBatch(r.Context(), h.effectiveBaseURL(r), req.URLs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve urls")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// SyncArticleNote handles POST /api/v1/articles/{id}/sync-note supporting both passive push
// and active pull from a configured SiYuan Note instance.
func (h *Handler) SyncArticleNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Source        string `json:"source"`
		Mode          string `json:"mode"`
		Note          string `json:"note"`
		SiYuanBlockID string `json:"siyuan_block_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		writeError(w, http.StatusNotFound, "article not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load article")
		return
	}

	blockID := strings.TrimSpace(req.SiYuanBlockID)
	if !meta.IsValidSiYuanBlockID(blockID) {
		writeError(w, http.StatusBadRequest, "invalid siyuan_block_id")
		return
	}
	if blockID == "" {
		blockID = art.SiYuanBlockID
	}

	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "" {
		if strings.TrimSpace(req.Note) != "" {
			source = "push"
		} else {
			source = "siyuan"
		}
	}

	var incoming, sourceKind string
	switch source {
	case "push":
		incoming = strings.TrimSpace(req.Note)
		if incoming == "" {
			writeError(w, http.StatusBadRequest, "note is required for push sync")
			return
		}
		sourceKind = "push"
	case "siyuan":
		if blockID == "" {
			writeError(w, http.StatusBadRequest, "siyuan_block_id is required to pull from SiYuan")
			return
		}
		cfg, cErr := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
		if cErr != nil {
			h.logger.Error("load siyuan config failed", "err", cErr)
			writeError(w, http.StatusInternalServerError, "failed to load siyuan config")
			return
		}
		if cfg.Endpoint == "" {
			writeError(w, http.StatusBadRequest, "siyuan api endpoint is not configured")
			return
		}
		var fErr error
		incoming, sourceKind, fErr = connectors.FetchSiYuanBlockMarkdown(r.Context(), cfg, blockID, nil)
		if fErr != nil {
			if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", fErr.Error(), false); recErr != nil {
				h.logger.Warn("record siyuan sync error failed", "err", recErr)
			}
			h.logger.Warn("siyuan pull failed", "article_id", art.ID, "block_id", blockID, "endpoint", logging.RedactURL(cfg.Endpoint), "err", fErr)
			writeError(w, http.StatusBadGateway, "failed to pull note from SiYuan: "+fErr.Error())
			return
		}
		if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, meta.NowRFC3339(), "", true); recErr != nil {
			h.logger.Warn("record siyuan sync status failed", "err", recErr)
		}
	default:
		writeError(w, http.StatusBadRequest, "source must be 'push' or 'siyuan'")
		return
	}

	merged := connectors.MergeSyncedNote(art.UserNote, incoming, req.Mode, blockID)
	patch := meta.ArticlePatch{UserNote: &merged}
	if strings.TrimSpace(req.SiYuanBlockID) != "" {
		patch.SiYuanBlockID = &blockID
	}
	updated, err := h.metaDB.UpdateArticle(r.Context(), art.ID, patch)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := vault.SyncArticleMeta(h.vaultDir, updated); err != nil {
		h.logger.Error("sync meta.json after note sync failed", "article_id", art.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "updated database but failed syncing meta.json")
		return
	}
	h.notifyFTS()
	writeJSON(w, http.StatusOK, map[string]any{
		"article":      updated,
		"source_kind":  sourceKind,
		"synced_chars": utf8.RuneCountInString(incoming),
	})
}

// GetSiYuanConfig handles GET /api/v1/integrations/siyuan/config returning redacted settings.
func (h *Handler) GetSiYuanConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
	if err != nil {
		h.logger.Error("get siyuan config failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load siyuan config")
		return
	}
	writeJSON(w, http.StatusOK, cfg.Redacted())
}

// UpdateSiYuanConfig handles PUT /api/v1/integrations/siyuan/config.
func (h *Handler) UpdateSiYuanConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint        string `json:"endpoint"`
		APIToken        string `json:"api_token"`
		ClearToken      bool   `json:"clear_token"`
		AllowPrivateLAN bool   `json:"allow_private_lan"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := connectors.SaveSiYuanConfigUpdate(r.Context(), h.metaDB, connectors.SiYuanConfigUpdate{
		Endpoint:        req.Endpoint,
		APIToken:        req.APIToken,
		ClearToken:      req.ClearToken,
		AllowPrivateLAN: req.AllowPrivateLAN,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg.Redacted())
}

// TestSiYuan handles POST /api/v1/integrations/siyuan/test.
func (h *Handler) TestSiYuan(w http.ResponseWriter, r *http.Request) {
	cfg, err := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load siyuan config")
		return
	}
	if cfg.Endpoint == "" {
		writeError(w, http.StatusBadRequest, "siyuan endpoint is not configured")
		return
	}
	ver, err := connectors.TestSiYuanConnection(r.Context(), cfg, nil)
	if err != nil {
		if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", err.Error(), false); recErr != nil {
			h.logger.Warn("record siyuan test error failed", "err", recErr)
		}
		h.logger.Warn("api siyuan connection test failed", "endpoint", logging.RedactURL(cfg.Endpoint), "err", err)
		writeError(w, http.StatusBadGateway, "siyuan connection test failed: "+err.Error())
		return
	}
	if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", "", true); recErr != nil {
		h.logger.Warn("clear siyuan error failed", "err", recErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": ver})
}
