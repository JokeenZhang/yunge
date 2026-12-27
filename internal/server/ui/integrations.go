package ui

import (
	"errors"
	"fmt"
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

func uiURLHashVariants(canon string) []string {
	hashes := []string{capture.URLHash(canon)}
	if u, err := url.Parse(canon); err == nil {
		var alt string
		if strings.HasSuffix(u.Path, "/") && u.Path != "/" {
			u.Path = strings.TrimRight(u.Path, "/")
			alt = u.String()
		} else if u.Path != "" && !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
			alt = u.String()
		}
		if alt != "" && alt != canon {
			altHash := capture.URLHash(alt)
			if altHash != hashes[0] {
				hashes = append(hashes, altHash)
			}
		}
	}
	return hashes
}

// GoArticleRedirect handles GET /go/{id} redirecting to the canonical short article page.
func (h *Handler) GoArticleRedirect(w http.ResponseWriter, r *http.Request) {
	art, err := h.metaDB.GetArticle(r.Context(), r.PathValue("id"))
	if errors.Is(err, meta.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("go article redirect lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/articles/"+art.PublicID(), http.StatusFound)
}

// GoJumpPage handles GET /go?url=... jumping directly to an archived article or rendering a capture prompt.
func (h *Handler) GoJumpPage(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	canon, _, err := capture.CanonicalizeURL(rawURL)
	if err != nil {
		http.Error(w, "无效的 http/https 链接", http.StatusBadRequest)
		return
	}
	hashes := uiURLHashVariants(canon)
	found, lErr := h.metaDB.LookupArticleLinksByURLHashes(r.Context(), hashes)
	if lErr != nil {
		h.logger.Error("go jump lookup failed", "url", logging.RedactURL(canon), "err", lErr)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	for _, hsh := range hashes {
		if target, ok := found[hsh]; ok {
			pubID := target.ShortID
			if pubID == "" {
				pubID = target.ID
			}
			http.Redirect(w, r, "/articles/"+pubID, http.StatusFound)
			return
		}
	}
	sidebar, sErr := h.buildSidebar(r.Context(), "", "", "", "")
	if sErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNotFound)
	h.exec(w, "go_missing.html", map[string]any{
		"Title":     "尚未归档 · 芸阁",
		"Sidebar":   sidebar,
		"TargetURL": rawURL,
	})
}

// SyncArticleSiYuanSubmit handles POST /articles/{id}/sync-siyuan pulling notes from the configured SiYuan instance.
func (h *Handler) SyncArticleSiYuanSubmit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := h.metaDB.GetArticle(r.Context(), id)
	if errors.Is(err, meta.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui sync siyuan parse form failed", "article_id", art.ID, "err", err)
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("请求参数无效"), http.StatusSeeOther)
		return
	}
	blockID := strings.TrimSpace(r.FormValue("siyuan_block_id"))
	if !meta.IsValidSiYuanBlockID(blockID) {
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("思源块 ID 格式无效"), http.StatusSeeOther)
		return
	}
	if blockID == "" {
		blockID = art.SiYuanBlockID
	}
	if blockID == "" {
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("请先填写并保存思源块 ID"), http.StatusSeeOther)
		return
	}
	cfg, cErr := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
	if cErr != nil {
		h.logger.Error("ui sync siyuan load config failed", "article_id", art.ID, "err", cErr)
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("读取思源配置失败"), http.StatusSeeOther)
		return
	}
	if cfg.Endpoint == "" {
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("请先在「外部联动 → 思源笔记联动」中配置思源 API 地址"), http.StatusSeeOther)
		return
	}
	incoming, kind, fErr := connectors.FetchSiYuanBlockMarkdown(r.Context(), cfg, blockID, nil)
	if fErr != nil {
		if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", fErr.Error(), false); recErr != nil {
			h.logger.Warn("record siyuan pull error failed", "err", recErr)
		}
		h.logger.Warn("ui siyuan pull failed", "article_id", art.ID, "block_id", blockID, "endpoint", logging.RedactURL(cfg.Endpoint), "err", fErr)
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("思源同步失败："+fErr.Error()), http.StatusSeeOther)
		return
	}
	if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, meta.NowRFC3339(), "", true); recErr != nil {
		h.logger.Warn("record siyuan pull status failed", "err", recErr)
	}
	merged := connectors.MergeSyncedNote(art.UserNote, incoming, r.FormValue("mode"), blockID)
	patch := meta.ArticlePatch{UserNote: &merged, SiYuanBlockID: &blockID}
	updated, uErr := h.metaDB.UpdateArticle(r.Context(), art.ID, patch)
	if uErr != nil {
		http.Redirect(w, r, "/articles/"+art.PublicID()+"?msg="+urlQueryEscape("保存同步笔记失败："+uErr.Error()), http.StatusSeeOther)
		return
	}
	updated, sErr := vault.SyncArticleMetaWithDB(r.Context(), h.vaultDir, h.metaDB, updated)
	if sErr != nil {
		h.logger.Error("sync meta.json after ui siyuan pull failed", "article_id", art.ID, "err", sErr)
		http.Error(w, "failed syncing meta.json", http.StatusInternalServerError)
		return
	}
	h.notifyFTS()
	http.Redirect(w, r, "/articles/"+updated.PublicID()+"?msg="+urlQueryEscape(fmt.Sprintf("已从思源同步 %d 字（%s）", utf8.RuneCountInString(incoming), kind)), http.StatusSeeOther)
}

// SaveSiYuanConfigSubmit handles POST /backup/siyuan/config.
func (h *Handler) SaveSiYuanConfigSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.logger.Warn("ui parse siyuan config form failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("请求参数无效")+"#siyuan", http.StatusSeeOther)
		return
	}
	if _, err := connectors.SaveSiYuanConfigUpdate(r.Context(), h.metaDB, connectors.SiYuanConfigUpdate{
		Endpoint:        r.FormValue("endpoint"),
		APIToken:        r.FormValue("api_token"),
		ClearToken:      r.FormValue("clear_token") == "1",
		AllowPrivateLAN: r.FormValue("allow_private_lan") == "1",
	}); err != nil {
		h.logger.Warn("ui save siyuan config failed", "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("保存思源配置失败："+err.Error())+"#siyuan", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape("已保存思源笔记联动配置")+"#siyuan", http.StatusSeeOther)
}

// TestSiYuanSubmit handles POST /backup/siyuan/test.
func (h *Handler) TestSiYuanSubmit(w http.ResponseWriter, r *http.Request) {
	cfg, err := connectors.LoadSiYuanConfig(r.Context(), h.metaDB)
	if err != nil {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("读取思源配置失败")+"#siyuan", http.StatusSeeOther)
		return
	}
	if cfg.Endpoint == "" {
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("请先填写并保存思源 API 地址")+"#siyuan", http.StatusSeeOther)
		return
	}
	ver, err := connectors.TestSiYuanConnection(r.Context(), cfg, nil)
	if err != nil {
		if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", err.Error(), false); recErr != nil {
			h.logger.Warn("record siyuan test error failed", "err", recErr)
		}
		h.logger.Warn("ui siyuan connection test failed", "endpoint", logging.RedactURL(cfg.Endpoint), "err", err)
		http.Redirect(w, r, "/backup?err="+urlQueryEscape("思源连接测试失败："+err.Error())+"#siyuan", http.StatusSeeOther)
		return
	}
	if recErr := connectors.RecordSiYuanStatus(r.Context(), h.metaDB, "", "", true); recErr != nil {
		h.logger.Warn("clear siyuan error failed", "err", recErr)
	}
	msg := "思源笔记连接成功"
	if ver != "" {
		msg += "（内核版本 " + ver + "）"
	}
	http.Redirect(w, r, "/backup?msg="+urlQueryEscape(msg)+"#siyuan", http.StatusSeeOther)
}
