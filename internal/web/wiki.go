// wiki.go powers Ark's offline collaborative Wiki & Field Notes (/wiki, /api/wiki/*),
// with full revision history, 1-click restore, Home/AI search indexing, and explicit
// host-only AI write support.
package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// WikiPageView represents a collaborative Wiki page.
type WikiPageView struct {
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Category  string `json:"category"`
	Content   string `json:"content"`
	UpdatedBy string `json:"updated_by"`
	UpdatedAt string `json:"updated_at"`
	RevCount  int    `json:"rev_count"`
}

// WikiRevisionView represents a historical snapshot of a Wiki page.
type WikiRevisionView struct {
	ID        int64  `json:"id"`
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Category  string `json:"category"`
	Content   string `json:"content"`
	EditedBy  string `json:"edited_by"`
	EditNote  string `json:"edit_note"`
	CreatedAt string `json:"created_at"`
}

// AIWikiAction describes a Wiki write requested by the host inside ARK Chat.
type AIWikiAction struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Category string `json:"category"`
	Content  string `json:"content"`
	Mode     string `json:"mode"` // "replace" or "append"
	URL      string `json:"url"`
}

func (s *Server) ensureWikiTables() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS wiki_pages (
			slug TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			category TEXT NOT NULL DEFAULT 'General',
			content TEXT NOT NULL DEFAULT '',
			updated_by TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS wiki_revisions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			slug TEXT NOT NULL,
			title TEXT NOT NULL,
			category TEXT NOT NULL DEFAULT 'General',
			content TEXT NOT NULL DEFAULT '',
			edited_by TEXT NOT NULL DEFAULT '',
			edit_note TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_wiki_revs_slug ON wiki_revisions(slug, id DESC);
	`)
}

var nonSlugRE = regexp.MustCompile(`[^a-z0-9]+`)

func wikiSlugify(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonSlugRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-")
	}
	return s
}

func (s *Server) wikiAuthorForRequest(r *http.Request) string {
	if isLocalRequest(r) {
		return "Host"
	}
	ip := displayClientIP(clientHostFromReq(r))
	if ip != "" {
		c := s.getLANClient(ip)
		if c.AssignedName != "" {
			return c.AssignedName
		}
		return ip
	}
	return "Guest"
}

func (s *Server) saveWikiPage(slug, title, category, content, editedBy, editNote string) (WikiPageView, error) {
	if s.db == nil {
		return WikiPageView{}, fmt.Errorf("database unavailable")
	}
	s.ensureWikiTables()
	title = strings.TrimSpace(title)
	if title == "" {
		return WikiPageView{}, fmt.Errorf("title is required")
	}
	if len(title) > 140 {
		title = title[:140]
	}
	if slug == "" {
		slug = wikiSlugify(title)
	} else {
		slug = wikiSlugify(slug)
	}
	if slug == "" {
		slug = "page-" + randomHex(4)
	}
	category = strings.TrimSpace(category)
	if category == "" {
		category = "General"
	}
	if len(category) > 48 {
		category = category[:48]
	}
	if len(content) > 200000 {
		content = content[:200000]
	}
	editedBy = strings.TrimSpace(editedBy)
	if editedBy == "" {
		editedBy = "Host"
	}
	editNote = strings.TrimSpace(editNote)
	if len(editNote) > 160 {
		editNote = editNote[:160]
	}

	_, err := s.db.Exec(`
		INSERT INTO wiki_pages (slug, title, category, content, updated_by, updated_at)
		VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(slug) DO UPDATE SET
			title = excluded.title,
			category = excluded.category,
			content = excluded.content,
			updated_by = excluded.updated_by,
			updated_at = CURRENT_TIMESTAMP
	`, slug, title, category, content, editedBy)
	if err != nil {
		return WikiPageView{}, err
	}
	_, _ = s.db.Exec(`
		INSERT INTO wiki_revisions (slug, title, category, content, edited_by, edit_note, created_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
	`, slug, title, category, content, editedBy, editNote)

	p, _ := s.getWikiPage(slug)
	return p, nil
}

func (s *Server) listWikiPages(query, category string) ([]WikiPageView, []string) {
	if s.db == nil {
		return nil, nil
	}
	s.ensureWikiTables()
	rows, err := s.db.Query(`
		SELECT p.slug, p.title, p.category, p.content, p.updated_by, COALESCE(p.updated_at, ''),
		       (SELECT COUNT(*) FROM wiki_revisions r WHERE r.slug = p.slug)
		FROM wiki_pages p
		ORDER BY p.updated_at DESC, p.title ASC
	`)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()

	q := strings.ToLower(strings.TrimSpace(query))
	cat := strings.ToLower(strings.TrimSpace(category))
	catSet := make(map[string]bool)
	var pages []WikiPageView
	for rows.Next() {
		var p WikiPageView
		if rows.Scan(&p.Slug, &p.Title, &p.Category, &p.Content, &p.UpdatedBy, &p.UpdatedAt, &p.RevCount) != nil {
			continue
		}
		if p.Category != "" {
			catSet[p.Category] = true
		}
		if cat != "" && cat != "all" && strings.ToLower(p.Category) != cat {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(p.Title+" "+p.Category+" "+p.Content), q) {
			continue
		}
		pages = append(pages, p)
	}
	cats := make([]string, 0, len(catSet))
	for c := range catSet {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	return pages, cats
}

func (s *Server) getWikiPage(slug string) (WikiPageView, bool) {
	if s.db == nil {
		return WikiPageView{}, false
	}
	slug = wikiSlugify(slug)
	if slug == "" {
		return WikiPageView{}, false
	}
	s.ensureWikiTables()
	var p WikiPageView
	err := s.db.QueryRow(`
		SELECT p.slug, p.title, p.category, p.content, p.updated_by, COALESCE(p.updated_at, ''),
		       (SELECT COUNT(*) FROM wiki_revisions r WHERE r.slug = p.slug)
		FROM wiki_pages p WHERE p.slug = ?
	`, slug).Scan(&p.Slug, &p.Title, &p.Category, &p.Content, &p.UpdatedBy, &p.UpdatedAt, &p.RevCount)
	if err != nil {
		return WikiPageView{}, false
	}
	return p, true
}

func (s *Server) listWikiRevisions(slug string) []WikiRevisionView {
	if s.db == nil {
		return nil
	}
	slug = wikiSlugify(slug)
	if slug == "" {
		return nil
	}
	rows, err := s.db.Query(`
		SELECT id, slug, title, category, content, edited_by, edit_note, COALESCE(created_at, '')
		FROM wiki_revisions
		WHERE slug = ?
		ORDER BY id DESC
		LIMIT 40
	`, slug)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var revs []WikiRevisionView
	for rows.Next() {
		var rv WikiRevisionView
		if rows.Scan(&rv.ID, &rv.Slug, &rv.Title, &rv.Category, &rv.Content, &rv.EditedBy, &rv.EditNote, &rv.CreatedAt) == nil {
			revs = append(revs, rv)
		}
	}
	return revs
}

func (s *Server) searchWikiPages(query string, maxHits int) []federatedHit {
	if s.db == nil || maxHits <= 0 {
		return nil
	}
	pages, _ := s.listWikiPages("", "")
	if len(pages) == 0 {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	terms := strings.Fields(q)
	type scored struct {
		p     WikiPageView
		score int
	}
	var matches []scored
	for _, p := range pages {
		lowT := strings.ToLower(p.Title)
		lowC := strings.ToLower(p.Content)
		sc := 0
		if q != "" && strings.Contains(lowT, q) {
			sc += 20
		}
		if q != "" && strings.Contains(lowC, q) {
			sc += 10
		}
		for _, term := range terms {
			if len(term) < 2 {
				continue
			}
			if strings.Contains(lowT, term) {
				sc += 6
			}
			if strings.Contains(lowC, term) {
				sc += 2
			}
		}
		if sc > 0 {
			matches = append(matches, scored{p: p, score: sc})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	if len(matches) > maxHits {
		matches = matches[:maxHits]
	}
	out := make([]federatedHit, 0, len(matches))
	for _, m := range matches {
		out = append(out, federatedHit{
			SourceType: "wiki",
			Title:      m.p.Title + " (Wiki)",
			CleanTitle: m.p.Title,
			SourcePath: "wiki://" + m.p.Slug,
			URL:        "/wiki?slug=" + m.p.Slug,
			Text:       m.p.Content,
			Snippet:    extractBestSnippet(m.p.Content, query),
		})
	}
	return out
}

// Explicit AI Wiki-write detection: strictly matches "\bwiki\b" (never "wikipedia")
// combined with an explicit write/create/update/add/save verb.
var explicitWikiWriteRE1 = regexp.MustCompile(`(?i)\b(write|add|create|save|put|update|edit|document|log|record|append)\b.{0,45}\bwiki\b`)
var explicitWikiWriteRE2 = regexp.MustCompile(`(?i)\bwiki\b.{0,30}\b(page|entry|article|note|update|write|add|create|save|append)\b`)

func isExplicitWikiWriteRequest(q string) bool {
	s := strings.TrimSpace(q)
	if s == "" {
		return false
	}
	return explicitWikiWriteRE1.MatchString(s) || explicitWikiWriteRE2.MatchString(s)
}

var aiWikiBlockRE = regexp.MustCompile("(?s)```ark_wiki\\s*(\\{.*?\\})\\s*```")

func extractAIWikiAction(answer string) (cleaned string, act *AIWikiAction) {
	m := aiWikiBlockRE.FindStringSubmatchIndex(answer)
	if m == nil {
		return answer, nil
	}
	rawJSON := answer[m[2]:m[3]]
	var parsed AIWikiAction
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return answer, nil
	}
	if strings.TrimSpace(parsed.Title) == "" || strings.TrimSpace(parsed.Content) == "" {
		return answer, nil
	}
	if parsed.Category == "" {
		parsed.Category = "General"
	}
	if parsed.Mode != "append" {
		parsed.Mode = "replace"
	}
	cleaned = strings.TrimSpace(answer[:m[0]] + "\n" + answer[m[1]:])
	return cleaned, &parsed
}

func (s *Server) handleWikiPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.trackLANClient(r)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cat := strings.TrimSpace(r.URL.Query().Get("cat"))
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	pages, cats := s.listWikiPages(q, cat)

	var active *WikiPageView
	var revs []WikiRevisionView
	if slug != "" {
		if p, ok := s.getWikiPage(slug); ok {
			active = &p
			revs = s.listWikiRevisions(p.Slug)
		}
	} else if len(pages) > 0 {
		p := pages[0]
		active = &p
		revs = s.listWikiRevisions(p.Slug)
	}

	data := PageData{
		Title:            "Wiki",
		ActiveNav:        "wiki",
		WikiPages:        pages,
		WikiPage:         active,
		WikiRevisions:    revs,
		WikiCategories:   cats,
		InitialQuery:     q,
		SelectedCategory: cat,
		FlashMsg:         strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashErr:         strings.TrimSpace(r.URL.Query().Get("err")),
	}
	s.render(w, r, "wiki.html", data)
}

func (s *Server) handleAPIWikiPages(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	pages, cats := s.listWikiPages(r.URL.Query().Get("q"), r.URL.Query().Get("cat"))
	if pages == nil {
		pages = []WikiPageView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pages": pages, "categories": cats})
}

func (s *Server) handleAPIWikiPage(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	slug := r.URL.Query().Get("slug")
	p, ok := s.getWikiPage(slug)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "wiki page not found")
		return
	}
	revs := s.listWikiRevisions(p.Slug)
	if revs == nil {
		revs = []WikiRevisionView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "page": p, "revisions": revs})
}

func (s *Server) handleAPIWikiSave(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.trackLANClient(r)
	if !isLocalRequest(r) {
		ip := displayClientIP(clientHostFromReq(r))
		if s.getLANClient(ip).Banned {
			writeJSONError(w, http.StatusForbidden, "banned from editing")
			return
		}
	}
	var slug, title, category, content, editNote string
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		var body struct {
			Slug     string `json:"slug"`
			Title    string `json:"title"`
			Category string `json:"category"`
			Content  string `json:"content"`
			EditNote string `json:"edit_note"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512*1024)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		slug, title, category, content, editNote = body.Slug, body.Title, body.Category, body.Content, body.EditNote
	} else {
		slug = r.FormValue("slug")
		title = r.FormValue("title")
		category = r.FormValue("category")
		content = r.FormValue("content")
		editNote = r.FormValue("edit_note")
	}
	p, err := s.saveWikiPage(slug, title, category, content, s.wikiAuthorForRequest(r), editNote)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "page": p, "url": "/wiki?slug=" + p.Slug})
}

func (s *Server) handleAPIWikiRestore(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if !isLocalRequest(r) {
		ip := displayClientIP(clientHostFromReq(r))
		if s.getLANClient(ip).Banned {
			writeJSONError(w, http.StatusForbidden, "banned from editing")
			return
		}
	}
	revID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("revision_id")), 10, 64)
	if err != nil || revID <= 0 || s.db == nil {
		writeJSONError(w, http.StatusBadRequest, "valid revision_id required")
		return
	}
	var rv WikiRevisionView
	err = s.db.QueryRow(`SELECT id, slug, title, category, content FROM wiki_revisions WHERE id = ?`, revID).
		Scan(&rv.ID, &rv.Slug, &rv.Title, &rv.Category, &rv.Content)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "revision not found")
		return
	}
	p, err := s.saveWikiPage(rv.Slug, rv.Title, rv.Category, rv.Content, s.wikiAuthorForRequest(r), fmt.Sprintf("Restored revision #%d", rv.ID))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "page": p})
}

func (s *Server) handleAPIWikiDelete(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	slug := wikiSlugify(r.FormValue("slug"))
	if slug == "" || s.db == nil {
		writeJSONError(w, http.StatusBadRequest, "missing slug")
		return
	}
	_, _ = s.db.Exec(`DELETE FROM wiki_pages WHERE slug = ?`, slug)
	_, _ = s.db.Exec(`DELETE FROM wiki_revisions WHERE slug = ?`, slug)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
