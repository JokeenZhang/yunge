# global-search Specification

## Purpose

TBD - created by archiving change global-search. Update Purpose after archive.

## Requirements

### Requirement: Multi-entity global search service
The system SHALL provide a shared search service that queries articles, authors, sites/bloggers, collections, and tags with scope filtering (`all`, `articles`, `authors`, `sites`, `collections`, `tags`).

#### Scenario: Search matches all entity types
- **WHEN** a user searches with `scope=all` and a keyword matching an article body, an author name, a site title, a collection name, and a tag
- **THEN** the response includes matching entries in each corresponding entity list along with aggregate counts

#### Scenario: Low-value articles excluded by default
- **WHEN** a search runs without `include_low_value=1` and a `low_value` article matches
- **THEN** the article is excluded from results and `hidden_low_value` reports the hidden count

### Requirement: Short-term and hybrid matching across notes and metadata
The system SHALL support searching across article title, author, excerpt, `user_note`, site title, site host, tags, and body text for queries where all tokens have at least 3 runes, and SHALL fall back to multi-field metadata/note LIKE matching (title, author, excerpt, `user_note`, site title, site host, tags) when the query or any whitespace-separated token is shorter than 3 runes due to SQLite FTS5 trigram constraints.

#### Scenario: Short query matches author and user note
- **WHEN** a user searches a 2-character keyword present in an article's `user_note` or `author`
- **THEN** the article is returned via LIKE fallback matching

#### Scenario: Long query unions FTS5 and fresh metadata/note matches
- **WHEN** a user searches a keyword with `>= 3` runes where an article's `user_note` was updated before async FTS indexing finishes
- **THEN** the article is still returned with FTS5 hits ordered first

### Requirement: User note FTS indexing
The system SHALL include non-empty `user_note` content in the article FTS5 `body_text` document during background indexing and full vault rebuilds, and SHALL reset `fts_indexed` and wake the FTS worker when `user_note` is updated.

#### Scenario: Rebuilding index preserves user note searchability
- **WHEN** `vault.RebuildIndex` runs on hot or cold articles containing `user_note`
- **THEN** the FTS5 index contains the `user_note` text

### Requirement: Author filtering
The system SHALL support filtering articles by exact author name (case-insensitive, trimmed) via `GET /api/v1/articles?author=...` and `GET /?author=...`, and SHALL expose clickable author links on article detail pages.

#### Scenario: Click author link from article page
- **WHEN** a user opens an article that has an author and clicks the author metadata link
- **THEN** the browser navigates to `/?author=<encoded-author>` showing articles by that author

### Requirement: Global search REST API and authors endpoint
The system SHALL expose `GET /api/v1/global-search` and `GET /api/v1/authors` protected by the existing API authentication middleware while keeping `GET /api/v1/search` backward-compatible.

#### Scenario: Query global search API
- **WHEN** an authorized client calls `GET /api/v1/global-search?q=golang&scope=all`
- **THEN** the server returns `200 OK` JSON with entity arrays, counts, engine, and pagination metadata

### Requirement: Three-part global search UI
The system SHALL provide a global search trigger in the sidebar and mobile header, a `Cmd/Ctrl+K` quick-search modal using safe DOM rendering (no `innerHTML`), and a standalone `/search` results page.

#### Scenario: Open quick search modal with keyboard shortcut
- **WHEN** a user presses `Cmd+K` or `Ctrl+K`
- **THEN** the global search modal opens, focuses the input, debounces requests to `/api/v1/global-search`, and renders highlighted snippets safely without `innerHTML`
