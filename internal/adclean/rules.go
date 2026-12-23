package adclean

import (
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
)

// MatchType constants for non-destructive body ad-cleaning rules.
const (
	MatchTypeCSS        = "css"
	MatchTypeBlockRegex = "block_regex"
)

// Rule aliases meta.AdCleanRule so storage, vault sync, and runtime cleaning share one definition.
type Rule = meta.AdCleanRule

// BuiltinRules returns the default conservative ad-cleaning rules.
func BuiltinRules() []Rule {
	return meta.BuiltinAdCleanRules()
}

// RuleMatchesHost reports whether r applies to the given site host.
func RuleMatchesHost(r Rule, siteHost string) bool {
	scope := strings.ToLower(strings.TrimSpace(r.ScopeHost))
	if scope == "" {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(siteHost))
	if h == scope {
		return true
	}
	return strings.HasSuffix(h, "."+scope)
}
