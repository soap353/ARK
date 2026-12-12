// content_opds.go serves an OPDS 1.2 Atom XML catalog at /opds so e-readers
// (KOReader, Calibre, Thorium, etc.) can browse and download Ark's local books and ZIM archives.
package web

import (
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Feature #42: OPDS 1.2 Catalog Feed (/opds)
// ---------------------------------------------------------------------------

type opdsFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	XmlnsO  string      `xml:"xmlns:opds,attr"`
	XmlnsDC string      `xml:"xmlns:dc,attr"`
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Author  *opdsAuthor `xml:"author,omitempty"`
	Links   []opdsLink  `xml:"link"`
	Entries []opdsEntry `xml:"entry"`
}

type opdsAuthor struct {
	Name string `xml:"name"`
}

type opdsLink struct {
	Rel    string `xml:"rel,attr"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr,omitempty"`
	Title  string `xml:"title,attr,omitempty"`
	Length int64  `xml:"length,attr,omitempty"`
}

type opdsEntry struct {
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Author  *opdsAuthor `xml:"author,omitempty"`
	Summary string      `xml:"summary,omitempty"`
	Links   []opdsLink  `xml:"link"`
}

func writeOPDSXML(w http.ResponseWriter, kind string, feed opdsFeed) {
	w.Header().Set("Content-Type", fmt.Sprintf("application/atom+xml;profile=opds-catalog;kind=%s;charset=utf-8", kind))
	_, _ = w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	_ = enc.Encode(feed)
}

func (s *Server) requireOPDSEnabled(w http.ResponseWriter) bool {
	if !s.isSettingEnabled("opds_enabled", true) {
		http.Error(w, "OPDS Catalog Feed is disabled. Enable it in Settings -> General.", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) opdsDeviceName() string {
	settings := s.fetchSettings()
	name := strings.TrimSpace(settings["device_name"])
	if name == "" {
		return "Ark"
	}
	return name
}

func opdsMIMEForExt(name string) (mime string, supported bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".epub":
		return "application/epub+zip", true
	case ".pdf":
		return "application/pdf", true
	case ".mobi":
		return "application/x-mobipocket-ebook", true
	case ".azw3":
		return "application/vnd.amazon.ebook", true
	case ".cbz":
		return "application/vnd.comicbook+zip", true
	case ".cbr":
		return "application/vnd.comicbook-rar", true
	case ".txt":
		return "text/plain; charset=utf-8", true
	case ".md":
		return "text/markdown; charset=utf-8", true
	case ".html", ".htm":
		return "text/html", true
	default:
		return "", false
	}
}

type opdsMediaBook struct {
	Title   string
	SubDir  string
	RelName string
	Size    int64
	ModTime time.Time
	MIME    string
}

func (s *Server) scanOPDSMediaBooks(filter string) []opdsMediaBook {
	if s.dataDir == "" {
		return nil
	}
	lowF := strings.ToLower(strings.TrimSpace(filter))
	var out []opdsMediaBook
	for _, sub := range []string{"docs", "media"} {
		dir := filepath.Join(s.dataDir, sub)
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d == nil || d.IsDir() {
				return nil
			}
			base := d.Name()
			if strings.HasPrefix(base, ".") || strings.HasSuffix(strings.ToLower(base), ".part") {
				return nil
			}
			mime, ok := opdsMIMEForExt(base)
			if !ok {
				return nil
			}
			rel, rerr := filepath.Rel(dir, p)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			title := strings.TrimSuffix(base, filepath.Ext(base))
			title = strings.ReplaceAll(title, "_", " ")
			if lowF != "" && !strings.Contains(strings.ToLower(title+" "+relSlash), lowF) {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			out = append(out, opdsMediaBook{
				Title:   title,
				SubDir:  sub,
				RelName: relSlash,
				Size:    info.Size(),
				ModTime: info.ModTime(),
				MIME:    mime,
			})
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
	})
	return out
}

func (s *Server) handleOPDSRouter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOPDSEnabled(w) {
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/opds")
	trimmed = strings.TrimPrefix(trimmed, "/")

	switch {
	case trimmed == "":
		s.serveOPDSRoot(w)
	case trimmed == "opensearch.xml":
		s.serveOPDSOpenSearch(w)
	case trimmed == "all":
		s.serveOPDSAllFeed(w)
	case trimmed == "media":
		s.serveOPDSMediaFeed(w, "")
	case trimmed == "zim":
		s.serveOPDSZIMCatalogFeed(w)
	case strings.HasPrefix(trimmed, "zim/"):
		stem := strings.TrimPrefix(trimmed, "zim/")
		stem = filepath.Base(stem)
		s.serveOPDSZIMPagesFeed(w, r, stem)
	case trimmed == "search":
		s.serveOPDSSearchFeed(w, r)
	case strings.HasPrefix(trimmed, "files/"):
		s.serveOPDSFile(w, r, strings.TrimPrefix(trimmed, "files/"))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) baseOPDSLinks(selfHref string) []opdsLink {
	return []opdsLink{
		{Rel: "self", Href: selfHref, Type: "application/atom+xml;profile=opds-catalog"},
		{Rel: "start", Href: "/opds", Type: "application/atom+xml;profile=opds-catalog;kind=navigation"},
		{Rel: "search", Href: "/opds/opensearch.xml", Type: "application/opensearchdescription+xml", Title: "Search Ark Library"},
	}
}

func (s *Server) serveOPDSRoot(w http.ResponseWriter) {
	now := time.Now().UTC().Format(time.RFC3339)
	dev := s.opdsDeviceName()
	mediaCount := len(s.scanOPDSMediaBooks(""))
	zimCount := len(s.listLocalZIMStems())

	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:root",
		Title:   dev + " Ã¢â‚¬â€ OPDS Catalog",
		Updated: now,
		Author:  &opdsAuthor{Name: dev + " Almanac"},
		Links:   s.baseOPDSLinks("/opds"),
		Entries: []opdsEntry{
			{
				ID:      "urn:ark:opds:all",
				Title:   "All E-Books & Documents",
				Updated: now,
				Summary: fmt.Sprintf("Browse all local EPUB/PDF documents (%d) and ZIM archives (%d).", mediaCount, zimCount),
				Links:   []opdsLink{{Rel: "subsection", Href: "/opds/all", Type: "application/atom+xml;profile=opds-catalog;kind=acquisition"}},
			},
			{
				ID:      "urn:ark:opds:media",
				Title:   fmt.Sprintf("E-Books & PDFs (%d)", mediaCount),
				Updated: now,
				Summary: "Direct EPUB, PDF, CBZ, and document downloads stored in Ark.",
				Links:   []opdsLink{{Rel: "subsection", Href: "/opds/media", Type: "application/atom+xml;profile=opds-catalog;kind=acquisition"}},
			},
			{
				ID:      "urn:ark:opds:zim",
				Title:   fmt.Sprintf("ZIM Archives & Encyclopedias (%d)", zimCount),
				Updated: now,
				Summary: "Browse pages and articles from installed ZIM archives (Wikipedia, Gutenberg, Wikibooks, docs).",
				Links:   []opdsLink{{Rel: "subsection", Href: "/opds/zim", Type: "application/atom+xml;profile=opds-catalog;kind=navigation"}},
			},
		},
	}
	writeOPDSXML(w, "navigation", feed)
}

func (s *Server) serveOPDSOpenSearch(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/opensearchdescription+xml;charset=utf-8")
	dev := html.EscapeString(s.opdsDeviceName())
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<OpenSearchDescription xmlns="http://a9.com/-/spec/opensearch/1.1/">
  <ShortName>%s Library</ShortName>
  <Description>Search books and ZIM articles hosted on %s</Description>
  <Url type="application/atom+xml;profile=opds-catalog;kind=acquisition" template="/opds/search?q={searchTerms}"/>
</OpenSearchDescription>`, dev, dev)
}

func mediaBookToOPDSEntry(b opdsMediaBook) opdsEntry {
	parts := strings.Split(b.RelName, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	href := "/opds/files/" + url.PathEscape(b.SubDir) + "/" + strings.Join(parts, "/")
	return opdsEntry{
		ID:      "urn:ark:file:" + b.SubDir + ":" + b.RelName,
		Title:   b.Title,
		Updated: b.ModTime.UTC().Format(time.RFC3339),
		Summary: fmt.Sprintf("%s (%s)", filepath.Ext(b.RelName), formatHumanBytes(b.Size)),
		Links: []opdsLink{
			{
				Rel:    "http://opds-spec.org/acquisition",
				Href:   href,
				Type:   b.MIME,
				Length: b.Size,
			},
		},
	}
}

func (s *Server) serveOPDSMediaFeed(w http.ResponseWriter, filter string) {
	books := s.scanOPDSMediaBooks(filter)
	entries := make([]opdsEntry, 0, len(books))
	for _, b := range books {
		entries = append(entries, mediaBookToOPDSEntry(b))
	}
	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:media",
		Title:   s.opdsDeviceName() + " Ã¢â‚¬â€ E-Books & PDFs",
		Updated: time.Now().UTC().Format(time.RFC3339),
		Links:   s.baseOPDSLinks("/opds/media"),
		Entries: entries,
	}
	writeOPDSXML(w, "acquisition", feed)
}

func (s *Server) serveOPDSAllFeed(w http.ResponseWriter) {
	books := s.scanOPDSMediaBooks("")
	entries := make([]opdsEntry, 0, len(books)+32)
	for _, b := range books {
		entries = append(entries, mediaBookToOPDSEntry(b))
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, stem := range s.listLocalZIMStems() {
		zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
		arc, err := getZIMArchive(zimPath, stem)
		if err != nil {
			continue
		}
		recs, _, _ := arc.listPages(0, 15, "")
		for _, rec := range recs {
			if strings.EqualFold(rec.title, "Main Page") {
				continue
			}
			artURL := buildZIMArticleHref(stem, rec.ns, rec.url)
			entries = append(entries, opdsEntry{
				ID:      "urn:ark:zim:" + stem + ":" + rec.url,
				Title:   fmt.Sprintf("%s Ã¢â‚¬â€ %s", rec.title, stem),
				Updated: now,
				Summary: "HTML article / book from " + stem,
				Links: []opdsLink{
					{Rel: "http://opds-spec.org/acquisition", Href: artURL + "?download=1", Type: "text/html"},
					{Rel: "alternate", Href: artURL, Type: "text/html"},
				},
			})
		}
	}
	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:all",
		Title:   s.opdsDeviceName() + " Ã¢â‚¬â€ All Books & Documents",
		Updated: now,
		Links:   s.baseOPDSLinks("/opds/all"),
		Entries: entries,
	}
	writeOPDSXML(w, "acquisition", feed)
}

func (s *Server) serveOPDSZIMCatalogFeed(w http.ResponseWriter) {
	now := time.Now().UTC().Format(time.RFC3339)
	stems := s.listLocalZIMStems()
	entries := make([]opdsEntry, 0, len(stems))
	for _, stem := range stems {
		zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
		title := strings.ReplaceAll(stem, "_", " ")
		summary := "Local ZIM archive"
		if arc, err := getZIMArchive(zimPath, stem); err == nil {
			if mTitle, mDesc := arc.metadata(); mTitle != "" {
				title = mTitle
				if mDesc != "" {
					summary = mDesc
				}
			}
		}
		escStem := url.PathEscape(stem)
		entries = append(entries, opdsEntry{
			ID:      "urn:ark:zim:" + stem,
			Title:   title,
			Updated: now,
			Summary: summary,
			Links: []opdsLink{
				{Rel: "subsection", Href: "/opds/zim/" + escStem, Type: "application/atom+xml;profile=opds-catalog;kind=acquisition"},
				{Rel: "http://opds-spec.org/image/thumbnail", Href: "/api/library/icon?file=" + url.QueryEscape(stem+".zim") + "&cat=ZIM", Type: "image/png"},
			},
		})
	}
	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:zim",
		Title:   s.opdsDeviceName() + " Ã¢â‚¬â€ ZIM Libraries",
		Updated: now,
		Links:   s.baseOPDSLinks("/opds/zim"),
		Entries: entries,
	}
	writeOPDSXML(w, "navigation", feed)
}

func (s *Server) serveOPDSZIMPagesFeed(w http.ResponseWriter, r *http.Request, stem string) {
	if s.dataDir == "" || stem == "" || stem == "." || stem == ".." {
		http.NotFound(w, r)
		return
	}
	zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
	arc, err := getZIMArchive(zimPath, stem)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			offset = n
		}
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	const pageSize = 50
	recs, _, hasMore := arc.listPages(offset, pageSize, q)
	now := time.Now().UTC().Format(time.RFC3339)

	entries := make([]opdsEntry, 0, len(recs))
	for _, rec := range recs {
		artURL := buildZIMArticleHref(stem, rec.ns, rec.url)
		entries = append(entries, opdsEntry{
			ID:      "urn:ark:zim:" + stem + ":" + rec.url,
			Title:   rec.title,
			Updated: now,
			Links: []opdsLink{
				{Rel: "http://opds-spec.org/acquisition", Href: artURL + "?download=1", Type: "text/html"},
				{Rel: "alternate", Href: artURL, Type: "text/html"},
			},
		})
	}
	escStem := url.PathEscape(stem)
	selfURL := fmt.Sprintf("/opds/zim/%s?offset=%d", escStem, offset)
	if q != "" {
		selfURL += "&q=" + url.QueryEscape(q)
	}
	links := s.baseOPDSLinks(selfURL)
	if hasMore {
		nextURL := fmt.Sprintf("/opds/zim/%s?offset=%d", escStem, offset+len(recs))
		if q != "" {
			nextURL += "&q=" + url.QueryEscape(q)
		}
		links = append(links, opdsLink{Rel: "next", Href: nextURL, Type: "application/atom+xml;profile=opds-catalog;kind=acquisition"})
	}
	if offset > 0 {
		prevOff := offset - pageSize
		if prevOff < 0 {
			prevOff = 0
		}
		prevURL := fmt.Sprintf("/opds/zim/%s?offset=%d", escStem, prevOff)
		if q != "" {
			prevURL += "&q=" + url.QueryEscape(q)
		}
		links = append(links, opdsLink{Rel: "previous", Href: prevURL, Type: "application/atom+xml;profile=opds-catalog;kind=acquisition"})
	}

	displayTitle, _ := arc.metadata()
	if displayTitle == "" {
		displayTitle = strings.ReplaceAll(stem, "_", " ")
	}
	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:zim:" + stem,
		Title:   displayTitle,
		Updated: now,
		Links:   links,
		Entries: entries,
	}
	writeOPDSXML(w, "acquisition", feed)
}

func (s *Server) serveOPDSSearchFeed(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	now := time.Now().UTC().Format(time.RFC3339)
	var entries []opdsEntry
	for _, b := range s.scanOPDSMediaBooks(q) {
		entries = append(entries, mediaBookToOPDSEntry(b))
	}
	if q != "" {
		for _, stem := range s.listLocalZIMStems() {
			zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
			arc, err := getZIMArchive(zimPath, stem)
			if err != nil {
				continue
			}
			for _, rec := range arc.searchTitles(q, 15) {
				artURL := buildZIMArticleHref(stem, rec.ns, rec.url)
				entries = append(entries, opdsEntry{
					ID:      "urn:ark:zim:" + stem + ":" + rec.url,
					Title:   fmt.Sprintf("%s Ã¢â‚¬â€ %s", rec.title, stem),
					Updated: now,
					Links: []opdsLink{
						{Rel: "http://opds-spec.org/acquisition", Href: artURL + "?download=1", Type: "text/html"},
						{Rel: "alternate", Href: artURL, Type: "text/html"},
					},
				})
			}
		}
	}
	feed := opdsFeed{
		XmlnsO:  "http://opds-spec.org/2010/catalog",
		XmlnsDC: "http://purl.org/dc/terms/",
		ID:      "urn:ark:opds:search:" + url.QueryEscape(q),
		Title:   fmt.Sprintf("Search: %s Ã¢â‚¬â€ %s", q, s.opdsDeviceName()),
		Updated: now,
		Links:   s.baseOPDSLinks("/opds/search?q=" + url.QueryEscape(q)),
		Entries: entries,
	}
	writeOPDSXML(w, "acquisition", feed)
}

func (s *Server) serveOPDSFile(w http.ResponseWriter, r *http.Request, relPath string) {
	if s.dataDir == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(relPath, "/"), "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	sub := parts[0]
	if sub != "media" && sub != "docs" {
		http.NotFound(w, r)
		return
	}
	cleanRel := filepath.Clean(filepath.FromSlash(parts[1]))
	if cleanRel == "." || strings.HasPrefix(cleanRel, "..") || filepath.IsAbs(cleanRel) {
		http.NotFound(w, r)
		return
	}
	baseDir := filepath.Join(s.dataDir, sub)
	fullPath := filepath.Join(baseDir, cleanRel)
	if !strings.HasPrefix(fullPath, baseDir+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	if _, ok := opdsMIMEForExt(fullPath); !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, fullPath)
}

// ---------------------------------------------------------------------------
// Global Home Search & Offline Autocorrect (/api/search)
// ---------------------------------------------------------------------------

// GlobalSearchResult represents one matched item across Ark's offline subsystems.
type GlobalSearchResult struct {
	Title    string `json:"title"`
	Category string `json:"category"`
	Subtitle string `json:"subtitle,omitempty"`
	URL      string `json:"url"`
	Score    int    `json:"score"`
}
