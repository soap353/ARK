// content.go handles Ark's core content browsing and sharing pages:
//   - Library & Kiwix Catalog : scans data/zim and data/media, serves icons, checks updates
//   - Offline Maps & Pins     : renders /maps, saves/deletes map_markers, triggers map extracts
//   - Field Guide & Tools     : renders /field-guide (Remedy/Triage) and /tools (Calculators)
//   - LAN Drop (/lan-drop)    : shared local bulletin board & file drop (up to 256 MB)
//   - OPDS 1.2 (/opds)        : Atom XML catalog so e-readers (KOReader, Calibre) can pull books
//   - Global Search (/api/search): fast cross-app title search with Levenshtein typo correction
package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"html/template"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ark/internal/ai"
	"ark/internal/fieldguide"
	"ark/internal/jobs"
	"ark/internal/kiwix"
	"ark/internal/storage"
	"ark/internal/system"
)
// MapArchiveView represents a .pmtiles archive on disk in ArkData/maps.
type MapArchiveView struct {
	Name       string     `json:"name"`
	Title      string     `json:"title"`
	FileName   string     `json:"file_name"`
	FileURL    string     `json:"file_url"`
	SizeText   string     `json:"size_text"`
	TileType   string     `json:"tile_type"`
	MinZoom    int        `json:"min_zoom"`
	MaxZoom    int        `json:"max_zoom"`
	Bounds     [4]float64 `json:"bounds"`
	Center     [3]float64 `json:"center"`
	HasGeoMeta bool       `json:"has_geo_meta"`
}

func (s *Server) handleMapsViewer(w http.ResponseWriter, r *http.Request) {
	mapsDir := filepath.Join(s.dataDir, "maps")
	entries, _ := os.ReadDir(mapsDir)
	var archives []MapArchiveView
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".pmtiles") {
			continue
		}
		info, err := e.Info()
		sizeText := ""
		if err == nil {
			sizeText = formatHumanBytes(info.Size())
		}
		name := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		item := MapArchiveView{
			Name:     name,
			Title:    formatMapArchiveTitle(name),
			FileName: e.Name(),
			FileURL:  "/maps/files/" + e.Name(),
			SizeText: sizeText,
			TileType: "mvt",
			MinZoom:  0,
			MaxZoom:  15,
		}
		if meta, err := ParsePMTilesMeta(filepath.Join(mapsDir, e.Name())); err == nil {
			item.MinZoom = meta.MinZoom
			item.MaxZoom = meta.MaxZoom
			item.TileType = meta.TileType
			item.Bounds = meta.Bounds
			item.Center = meta.Center
			item.HasGeoMeta = meta.Bounds != [4]float64{}
		}
		archives = append(archives, item)
	}

	mapsRunning := false
	if s.db != nil {
		var status string
		if err := s.db.QueryRow(`SELECT status FROM app_states WHERE id = 'maps'`).Scan(&status); err == nil && status == "running" {
			mapsRunning = true
		}
	}

	selectedMap := strings.TrimSpace(r.URL.Query().Get("place"))
	if selectedMap == "" {
		selectedMap = strings.TrimSpace(r.URL.Query().Get("map"))
	}
	selectedMap = strings.TrimSuffix(selectedMap, ".pmtiles")
	if selectedMap == "" && len(archives) > 0 {
		selectedMap = archives[0].Name
	}
	pins := s.listMapPins()
	if archives == nil {
		archives = []MapArchiveView{}
	}
	if pins == nil {
		pins = []MapPinView{}
	}
	archivesJSON, _ := json.Marshal(archives)
	pinsJSON, _ := json.Marshal(pins)

	data := PageData{
		Title:           "Maps",
		ActiveNav:       "maps",
		MapArchives:     archives,
		MapArchivesJSON: template.JS(archivesJSON),
		SelectedMap:     selectedMap,
		MapsRunning:     mapsRunning,
		CountryMaps:     kiwix.GetCountryMapOptions(),
		USStateMaps:     kiwix.GetAllUSStateMaps(),
		MapPins:         pins,
		MapPinsJSON:     template.JS(pinsJSON),
		FlashMsg:        strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashErr:        strings.TrimSpace(r.URL.Query().Get("err")),
	}
	s.render(w, r, "maps.html", data)
}
// MapPinView represents a saved custom map bookmark/marker on /maps.
type MapPinView struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	Category  string  `json:"category"`
	Note      string  `json:"note"`
	CreatedAt string  `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Dedicated Kiwix Library Catalog Page (/kiwix) & Library Disk Manager (/library)
// ---------------------------------------------------------------------------

func (s *Server) handleKiwixCatalogPage(w http.ResponseWriter, r *http.Request) {
	data := PageData{
		Title:        "Kiwix Library",
		ActiveNav:    "kiwix",
		CustomOPDS:   s.fetchSettings()["custom_opds_url"],
		InitialQuery: strings.TrimSpace(r.URL.Query().Get("q")),
	}
	s.render(w, r, "kiwix.html", data)
}

func (s *Server) handleAPILibraryDelete(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	redirectBase := "/library"
	if strings.TrimSpace(r.FormValue("redirect")) == "/system" {
		redirectBase = "/system"
	}

	rawRel := strings.TrimSpace(r.FormValue("rel_path"))
	if rawRel == "" || s.dataDir == "" {
		redirectWithQuery(w, r, redirectBase, "err", "Invalid file path")
		return
	}

	cleanSlash := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rawRel)))
	low := strings.ToLower(cleanSlash)
	allowedPrefix := strings.HasPrefix(low, "zim/") ||
		strings.HasPrefix(low, "maps/") ||
		strings.HasPrefix(low, "media/") ||
		low == "druglabels/druglabels.db"
	if !allowedPrefix || strings.Contains(low, "/.icons/") || low == "zim/library.xml" {
		redirectWithQuery(w, r, redirectBase, "err", "Only downloaded content files can be deleted here")
		return
	}

	absData, _ := filepath.Abs(s.dataDir)
	targetPath := filepath.Clean(filepath.Join(absData, filepath.FromSlash(cleanSlash)))
	if !strings.HasPrefix(targetPath, absData+string(filepath.Separator)) {
		redirectWithQuery(w, r, redirectBase, "err", "Path outside ArkData denied")
		return
	}

	// Evict open-metadata caches and cached ZIM icon tiles before removing file.
	if strings.HasSuffix(low, ".zim") {
		zimCacheMu.Lock()
		if existing, ok := zimCache[targetPath]; ok && existing != nil {
			existing.close()
			delete(zimCache, targetPath)
		}
		zimCacheMu.Unlock()
		stem := strings.TrimSuffix(filepath.Base(targetPath), filepath.Ext(targetPath))
		iconBase := filepath.Join(s.dataDir, "zim", ".icons", stem)
		_ = os.Remove(iconBase + ".png")
		_ = os.Remove(iconBase + ".miss")
	} else if strings.HasSuffix(low, ".pmtiles") {
		pmIndexCacheMu.Lock()
		delete(pmIndexCache, targetPath)
		pmIndexCacheMu.Unlock()
	}

	_, _ = storage.CascadeDelete(r.Context(), storage.DeleteCascadeConfig{
		DataDir:        s.dataDir,
		LibraryXMLPath: filepath.Join(s.dataDir, "zim", "library.xml"),
		DB:             s.db,
	}, storage.DeleteTarget{
		FilePath: cleanSlash,
	})

	redirectWithQuery(w, r, redirectBase, "msg", "Deleted "+filepath.Base(targetPath))
}

func (s *Server) handleAPILibraryUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	zimDir := filepath.Join(s.dataDir, "zim")
	entries, _ := os.ReadDir(zimDir)

	type zimUpdateStatus struct {
		FileName    string `json:"file_name"`
		Title       string `json:"title"`
		CurrentDate string `json:"current_date"`
		LatestDate  string `json:"latest_date"`
		LatestURL   string `json:"latest_url,omitempty"`
		HasUpdate   bool   `json:"has_update"`
	}

	opdsBase := kiwix.DefaultCatalogURL
	if override := strings.TrimSpace(os.Getenv("ARK_KIWIX_OPDS_URL")); override != "" {
		opdsBase = override
	}
	client := &http.Client{Timeout: 8 * time.Second}
	var results []zimUpdateStatus

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".zim") {
			continue
		}
		name := e.Name()
		baseNoExt := strings.TrimSuffix(name, ".zim")
		// Typical Kiwix filename ends with _YYYY-MM
		prefix := baseNoExt
		curDate := ""
		if idx := strings.LastIndex(baseNoExt, "_"); idx > 0 && len(baseNoExt)-idx-1 >= 7 {
			maybeDate := baseNoExt[idx+1:]
			if len(maybeDate) == 7 && maybeDate[4] == '-' {
				curDate = maybeDate
				prefix = baseNoExt[:idx]
			}
		}

		status := zimUpdateStatus{
			FileName:    name,
			Title:       prefix,
			CurrentDate: curDate,
		}
		feed, err := kiwix.FetchOPDSFeed(r.Context(), client, opdsBase, kiwix.FilterParams{
			Query: prefix,
			Limit: 3,
		})
		if err == nil && len(feed.Entries) > 0 {
			for _, ent := range feed.Entries {
				dl := ent.DirectZimURL()
				if dl == "" {
					continue
				}
				status.Title = ent.Title
				latestBase := filepath.Base(dl)
				if !strings.EqualFold(latestBase, name) {
					status.LatestURL = dl
					status.LatestDate = strings.Split(ent.Updated, "T")[0]
					status.HasUpdate = true
				}
				break
			}
		}
		results = append(results, status)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": results})
}

// ---------------------------------------------------------------------------
// Field Medical Conditions & Remedies Guide (/field-guide)
// ---------------------------------------------------------------------------

func (s *Server) handleFieldGuidePage(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	condSlug := strings.TrimSpace(r.URL.Query().Get("condition"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))

	guide, err := fieldguide.LoadGuide()
	var flashErr string
	if err != nil {
		flashErr = "Failed to load embedded Field Guide data: " + err.Error()
		guide = &fieldguide.Guide{}
	}
	remedies := guide.Search(q, condSlug, kind)

	data := PageData{
		Title:             "Remedy",
		ActiveNav:         "field-guide",
		FlashErr:          flashErr,
		GuideConditions:   guide.Conditions,
		GuideCategories:   guide.Categories,
		GuideRemedies:     remedies,
		InitialQuery:      q,
		SelectedCondition: condSlug,
		SelectedGuideKind: kind,
	}
	s.render(w, r, "field_guide.html", data)
}

func (s *Server) handleAPIZIMSuggest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	stem := filepath.Base(strings.TrimSpace(r.URL.Query().Get("stem")))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if s.dataDir == "" || stem == "" || q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"hits": []any{}})
		return
	}
	zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
	arc, err := getZIMArchive(zimPath, stem)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"hits": []any{}})
		return
	}
	recs := arc.searchTitles(q, 10)
	type suggestHit struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	hits := make([]suggestHit, 0, len(recs))
	for _, rec := range recs {
		hits = append(hits, suggestHit{
			Title: rec.title,
			URL:   buildZIMArticleHref(stem, rec.ns, rec.url),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
}

func (s *Server) handleAPIZIMPages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	stem := filepath.Base(strings.TrimSpace(r.URL.Query().Get("stem")))
	if s.dataDir == "" || stem == "" {
		writeJSON(w, http.StatusOK, map[string]any{"pages": []any{}, "total": 0, "next_offset": 0, "has_more": false})
		return
	}
	offset := 0
	if rawOff := strings.TrimSpace(r.URL.Query().Get("offset")); rawOff != "" {
		if n, err := strconv.Atoi(rawOff); err == nil && n > 0 {
			offset = n
		}
	}
	limit := 200
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	filter := strings.TrimSpace(r.URL.Query().Get("q"))
	zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
	arc, err := getZIMArchive(zimPath, stem)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"pages": []any{}, "total": 0, "next_offset": 0, "has_more": false})
		return
	}
	recs, total, hasMore := arc.listPages(offset, limit, filter)
	type pageHit struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	pages := make([]pageHit, 0, len(recs))
	for _, rec := range recs {
		pages = append(pages, pageHit{
			Title: rec.title,
			URL:   buildZIMArticleHref(stem, rec.ns, rec.url),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pages":       pages,
		"total":       total,
		"next_offset": offset + len(pages),
		"has_more":    hasMore,
	})
}

// ---------------------------------------------------------------------------
// Maps Country Extract & Custom Offline Map Pins (/maps)
// ---------------------------------------------------------------------------

func (s *Server) ensureMapMarkersTable() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS map_markers (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			lat REAL NOT NULL,
			lng REAL NOT NULL,
			category TEXT NOT NULL DEFAULT 'waypoint',
			note TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`)
}

func (s *Server) listMapPins() []MapPinView {
	if s.db == nil {
		return nil
	}
	s.ensureMapMarkersTable()
	rows, err := s.db.Query(`SELECT id, title, lat, lng, category, note, COALESCE(created_at, '') FROM map_markers ORDER BY rowid DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var pins []MapPinView
	for rows.Next() {
		var p MapPinView
		if err := rows.Scan(&p.ID, &p.Title, &p.Lat, &p.Lng, &p.Category, &p.Note, &p.CreatedAt); err == nil {
			pins = append(pins, p)
		}
	}
	return pins
}

func (s *Server) handleAPIMapsExtract(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.FormValue("ajax") == "1"
	slug := strings.TrimSpace(r.FormValue("slug"))
	opt := kiwix.FindCountryMapBySlug(slug)
	if opt == nil {
		if wantsJSON {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Unknown country/map slug"})
			return
		}
		http.Redirect(w, r, "/maps?err="+url.QueryEscape("Unknown country/map slug"), http.StatusSeeOther)
		return
	}
	if spaceRes, ok := s.checkDownloadSpace(r.Context(), "map_extract", opt.Slug, 0); ok && spaceRes.Status == "insufficient" {
		if wantsJSON {
			writeJSON(w, http.StatusInsufficientStorage, spaceRes)
			return
		}
		http.Redirect(w, r, "/maps?err="+url.QueryEscape(spaceRes.Message), http.StatusSeeOther)
		return
	}
	jobID := fmt.Sprintf("job-map-%d", time.Now().UnixNano())
	metaBytes, _ := json.Marshal(jobs.JobMetadata{
		OutputDir: filepath.Join(s.dataDir, "maps"),
	})
	if s.queue != nil {
		_ = s.queue.Submit(r.Context(), &jobs.Job{
			ID:          jobID,
			Type:        jobs.TypeMapExtract,
			Target:      opt.Slug,
			Status:      jobs.StatusPending,
			ProgressMsg: "Queued extract for " + opt.Name,
			Metadata:    string(metaBytes),
		})
	} else if s.db != nil {
		_, _ = s.db.Exec(`INSERT INTO jobs (id, type, target, status, progress_msg, metadata) VALUES (?, ?, ?, 'pending', ?, ?)`,
			jobID, jobs.TypeMapExtract, opt.Slug, "Queued extract for "+opt.Name, string(metaBytes))
	}
	if wantsJSON {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"job_id": jobID,
			"target": opt.Slug,
			"status": "pending",
		})
		return
	}
	http.Redirect(w, r, "/system", http.StatusSeeOther)
}

func (s *Server) handleAPIMapPins(w http.ResponseWriter, r *http.Request) {
	s.ensureMapMarkersTable()
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") || r.FormValue("format") == "json"
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"pins": s.listMapPins()})
	case http.MethodPost:
		action := strings.TrimSpace(r.FormValue("action"))
		if action == "delete" {
			if !s.isAdminRequest(r) {
				if wantsJSON {
					writeJSONError(w, http.StatusForbidden, "forbidden: deleting pins is only allowed from the local host or an admin IP")
					return
				}
				http.Error(w, "Forbidden: deleting pins is only allowed from the local host or an admin IP.", http.StatusForbidden)
				return
			}
			id := strings.TrimSpace(r.FormValue("id"))
			if s.db != nil && id != "" {
				_, _ = s.db.Exec(`DELETE FROM map_markers WHERE id = ?`, id)
			}
			if wantsJSON {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pins": s.listMapPins()})
				return
			}
			http.Redirect(w, r, "/maps?msg="+url.QueryEscape("Removed map pin"), http.StatusSeeOther)
			return
		}
		title := strings.TrimSpace(r.FormValue("title"))
		lat, err1 := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lat")), 64)
		lng, err2 := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lng")), 64)
		if title == "" || err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lng) || math.IsInf(lng, 0) || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
			if wantsJSON {
				writeJSONError(w, http.StatusBadRequest, "Valid title, latitude (-90..90), and longitude (-180..180) are required.")
				return
			}
			http.Redirect(w, r, "/maps?err="+url.QueryEscape("Valid title, latitude (-90..90), and longitude (-180..180) are required."), http.StatusSeeOther)
			return
		}
		if len(title) > 120 {
			title = title[:120]
		}
		cat := strings.TrimSpace(r.FormValue("category"))
		if cat == "" {
			cat = "waypoint"
		}
		if len(cat) > 32 {
			cat = cat[:32]
		}
		note := strings.TrimSpace(r.FormValue("note"))
		if len(note) > 1000 {
			note = note[:1000]
		}
		if s.db != nil {
			_, _ = s.db.Exec(`INSERT INTO map_markers (id, title, lat, lng, category, note) VALUES (?, ?, ?, ?, ?, ?)`,
				fmt.Sprintf("pin-%d", time.Now().UnixNano()), title, lat, lng, cat, note)
		}
		if wantsJSON {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pins": s.listMapPins()})
			return
		}
		http.Redirect(w, r, "/maps?msg="+url.QueryEscape("Saved offline map pin: "+title), http.StatusSeeOther)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) scanDiskLibraryItems(queryFilter, catFilter string) []LibraryItemView {
	q := strings.ToLower(strings.TrimSpace(queryFilter))
	cat := strings.ToLower(strings.TrimSpace(catFilter))

	// Load ZIM metadata index from library.xml when present
	zimMetaByBase := make(map[string]kiwix.LibraryBook)
	lm := kiwix.NewLibraryManager(filepath.Join(s.dataDir, "zim", "library.xml"), "")
	if books, err := lm.ListBooks(); err == nil {
		for _, b := range books {
			zimMetaByBase[strings.ToLower(filepath.Base(b.Path))] = b
		}
	}

	var items []LibraryItemView
	seenRel := make(map[string]bool)

	scanDir := func(subDir, category, openPrefix string) {
		fullDir := filepath.Join(s.dataDir, filepath.FromSlash(subDir))
		entries, err := os.ReadDir(fullDir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			low := strings.ToLower(name)
			if strings.HasSuffix(low, ".part") || low == "library.xml" {
				continue
			}
			if subDir == "zim" && !strings.HasSuffix(low, ".zim") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}

			title := name
			desc := ""
			stem := ""
			if subDir == "zim" {
				stem = strings.TrimSuffix(name, filepath.Ext(name))
				if meta, ok := zimMetaByBase[low]; ok && meta.Title != "" {
					title = meta.Title
					desc = meta.Description
				} else if arc, aerr := getZIMArchive(filepath.Join(fullDir, name), stem); aerr == nil {
					if mTitle, mDesc := arc.metadata(); mTitle != "" {
						title = mTitle
						desc = mDesc
					} else {
						title = strings.ReplaceAll(stem, "_", " ")
					}
				} else {
					title = strings.ReplaceAll(stem, "_", " ")
				}
			}

			relPath := filepath.ToSlash(filepath.Join(subDir, name))
			seenRel[strings.ToLower(relPath)] = true

			if cat != "" && cat != "all" && !strings.EqualFold(category, catFilter) {
				continue
			}
			if q != "" && !strings.Contains(strings.ToLower(title+" "+desc+" "+name+" "+category), q) {
				continue
			}

			openURL := openPrefix + url.PathEscape(name)
			if subDir == "zim" {
				openURL = "/read/zim/" + url.PathEscape(stem) + "/"
			}

			items = append(items, LibraryItemView{
				Title:       title,
				Description: desc,
				Stem:        stem,
				FileName:    name,
				RelPath:     relPath,
				Category:    category,
				Size:        formatHumanBytes(info.Size()),
				Date:        info.ModTime().Format("2006-01-02"),
				OpenURL:     openURL,
				IconURL:     "/api/library/icon?file=" + url.QueryEscape(name) + "&cat=" + url.QueryEscape(category),
			})
		}
	}

	scanDir("zim", "ZIM", "/a/kiwix/")
	scanDir("media/docs", "Documents", "/media/docs/")
	scanDir("media/video", "Video", "/media/video/")
	scanDir("media/music", "Music", "/media/music/")

	// Also surface catalog_items marked downloaded in SQLite that aren't already matched on disk
	if s.db != nil {
		rows, err := s.db.Query(`SELECT title, category, size_bytes, date, file_path FROM catalog_items WHERE is_downloaded = 1`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var title, category, date, fp string
				var sizeBytes int64
				if err := rows.Scan(&title, &category, &sizeBytes, &date, &fp); err == nil {
					rel := "zim/" + filepath.Base(fp)
					if seenRel[strings.ToLower(rel)] {
						continue
					}
					if cat != "" && cat != "all" && !strings.EqualFold(category, catFilter) {
						continue
					}
					if q != "" && !strings.Contains(strings.ToLower(title+" "+category), q) {
						continue
					}
					baseName := filepath.Base(fp)
					if baseName == "" || baseName == "." {
						baseName = title
					}
					stem := strings.TrimSuffix(baseName, filepath.Ext(baseName))
					items = append(items, LibraryItemView{
						Title:    title,
						FileName: baseName,
						Category: category,
						Size:     formatHumanBytes(sizeBytes),
						Date:     date,
						OpenURL:  "/read/zim/" + url.PathEscape(stem) + "/",
						IconURL:  "/api/library/icon?file=" + url.QueryEscape(baseName) + "&cat=" + url.QueryEscape(category),
					})
				}
			}
		}
	}

	sort.Slice(items, func(i, j int) bool {
		return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
	})
	return items
}

func (s *Server) handleAPILibraryIcon(w http.ResponseWriter, r *http.Request) {
	fileName := strings.TrimSpace(r.URL.Query().Get("file"))
	category := strings.TrimSpace(r.URL.Query().Get("cat"))
	low := strings.ToLower(fileName)

	// 1. Check local disk icon cache (<dataDir>/zim/.icons/<stem>.png) or extract embedded ZIM cover directly
	if s.dataDir != "" && fileName != "" {
		iconDir := filepath.Join(s.dataDir, "zim", ".icons")
		stem := strings.TrimSuffix(filepath.Base(low), filepath.Ext(low))
		cachedPath := filepath.Join(iconDir, stem+".png")
		if raw, err := os.ReadFile(cachedPath); err == nil && len(raw) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(raw))
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = w.Write(raw)
			return
		}
		if strings.HasSuffix(low, ".zim") {
			zimFile := filepath.Join(s.dataDir, "zim", filepath.Base(fileName))
			if arc, aerr := getZIMArchive(zimFile, stem); aerr == nil {
				if raw, mt := arc.embeddedIcon(); len(raw) > 0 {
					_ = os.MkdirAll(iconDir, 0755)
					_ = os.WriteFile(cachedPath, raw, 0644)
					w.Header().Set("Content-Type", mt)
					w.Header().Set("Cache-Control", "public, max-age=86400")
					_, _ = w.Write(raw)
					return
				}
			}
		}
		// Opportunistically fetch ZIM illustration thumbnail from OPDS once if online (unless disabled in tests)
		missMarker := filepath.Join(iconDir, stem+".miss")
		if strings.HasSuffix(low, ".zim") && os.Getenv("ARK_OFFLINE_ICONS") != "1" {
			if _, missErr := os.Stat(missMarker); os.IsNotExist(missErr) {
				queryStem := stem
				if idx := strings.LastIndex(stem, "_"); idx > 0 && len(stem)-idx-1 == 7 && stem[idx+5] == '-' {
					queryStem = stem[:idx]
				}
				opdsURL := kiwix.DefaultCatalogURL
				if override := strings.TrimSpace(os.Getenv("ARK_KIWIX_OPDS_URL")); override != "" {
					opdsURL = override
				}
				ctx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
				feed, err := kiwix.FetchOPDSFeed(ctx, &http.Client{Timeout: 1500 * time.Millisecond}, opdsURL, kiwix.FilterParams{
					Query: queryStem,
					Limit: 1,
				})
				cancel()
				if err == nil && len(feed.Entries) > 0 {
					if thumb := feed.Entries[0].ThumbnailURL(); thumb != "" {
						tCtx, tCancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
						tReq, _ := http.NewRequestWithContext(tCtx, http.MethodGet, thumb, nil)
						if tReq != nil {
							tResp, tErr := (&http.Client{Timeout: 1500 * time.Millisecond}).Do(tReq)
							if tErr == nil {
								imgBytes, _ := io.ReadAll(io.LimitReader(tResp.Body, 512*1024))
								tResp.Body.Close()
								if tResp.StatusCode == http.StatusOK && len(imgBytes) > 0 {
									_ = os.MkdirAll(iconDir, 0755)
									_ = os.WriteFile(cachedPath, imgBytes, 0644)
									tCancel()
									w.Header().Set("Content-Type", http.DetectContentType(imgBytes))
									w.Header().Set("Cache-Control", "public, max-age=86400")
									_, _ = w.Write(imgBytes)
									return
								}
							}
						}
						tCancel()
					}
				}
				_ = os.MkdirAll(iconDir, 0755)
				_ = os.WriteFile(missMarker, []byte("1"), 0644)
			}
		}
	}

	// 2. Crisp offline origin brand SVG fallback
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(originBrandSVG(low, category)))
}

func originBrandSVG(lowName, category string) string {
	switch {
	case strings.Contains(lowName, "wikimed") || strings.Contains(lowName, "medicine") || strings.Contains(lowName, "nhs") || strings.Contains(lowName, "cdc") || strings.Contains(lowName, "medline") || strings.Contains(lowName, "pathology"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#FCEAEA" stroke="#B91C1C" stroke-width="1.5"/><path d="M20 12h8v8h8v8h-8v8h-8v-8h-8v-8h8z" fill="#B91C1C"/></svg>`
	case strings.Contains(lowName, "wikipedia") || strings.Contains(lowName, "wiktionary") || strings.Contains(lowName, "wikibooks") || strings.Contains(lowName, "wikiversity") || strings.Contains(lowName, "wikivoyage"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#F5F2EB" stroke="#1C1F1D" stroke-width="1.5"/><text x="24" y="32" text-anchor="middle" font-family="Georgia,serif" font-weight="700" font-size="25" fill="#1C1F1D">W</text></svg>`
	case strings.Contains(lowName, "ifixit"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#E8F1FA" stroke="#0369A1" stroke-width="1.5"/><path d="M30 13a7 7 0 0 0-8.5 8.5L13 30l4.5 4.5 8.5-8.5A7 7 0 0 0 34.5 17l-4 4-3.5-3.5 3-4.5z" fill="#0369A1"/></svg>`
	case strings.Contains(lowName, "gutenberg"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#FBECE3" stroke="#C25E28" stroke-width="1.5"/><text x="24" y="30" text-anchor="middle" font-family="Georgia,serif" font-weight="700" font-size="18" fill="#C25E28">PG</text></svg>`
	case strings.Contains(lowName, "stackexchange") || strings.Contains(lowName, "stackoverflow"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#EAF2FB" stroke="#1E40AF" stroke-width="1.5"/><rect x="14" y="13" width="20" height="4" rx="1" fill="#1E40AF"/><rect x="14" y="20" width="20" height="4" rx="1" fill="#2563EB"/><rect x="14" y="27" width="20" height="4" rx="1" fill="#3B82F6"/><path d="M18 33h12l-6 6z" fill="#3B82F6"/></svg>`
	case strings.Contains(lowName, "ted_") || strings.Contains(lowName, "ted-"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#E62B1E"/><text x="24" y="30" text-anchor="middle" font-family="system-ui,sans-serif" font-weight="800" font-size="16" fill="#FFFFFF">TED</text></svg>`
	case strings.Contains(lowName, "devdocs") || strings.Contains(lowName, "freecodecamp") || strings.Contains(lowName, "python"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#1B2E26"/><text x="24" y="30" text-anchor="middle" font-family="monospace" font-weight="700" font-size="17" fill="#F5F2EB">&lt;/&gt;</text></svg>`
	case strings.EqualFold(category, "Video"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#ECE7DC" stroke="#525B54" stroke-width="1.5"/><polygon points="19,15 34,24 19,33" fill="#C25E28"/></svg>`
	case strings.EqualFold(category, "Music"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#E8F3EC" stroke="#2E6F40" stroke-width="1.5"/><path d="M20 33V16l14-3v17" fill="none" stroke="#2E6F40" stroke-width="2.5"/><circle cx="16.5" cy="33" r="3.5" fill="#2E6F40"/><circle cx="30.5" cy="30" r="3.5" fill="#2E6F40"/></svg>`
	case strings.EqualFold(category, "Documents"):
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#FDFBF7" stroke="#525B54" stroke-width="1.5"/><path d="M16 11h11l7 7v19H16z" fill="none" stroke="#1C1F1D" stroke-width="2"/><path d="M20 24h8M20 29h8" stroke="#C25E28" stroke-width="2"/></svg>`
	default:
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect width="48" height="48" rx="10" fill="#F5F2EB" stroke="#1B2E26" stroke-width="1.5"/><path d="M13 15.5A3.5 3.5 0 0 1 16.5 12H35v24H16.5A3.5 3.5 0 0 1 13 32.5z" fill="none" stroke="#1B2E26" stroke-width="2"/><path d="M13 31h22" stroke="#C25E28" stroke-width="2"/></svg>`
	}
}

func (s *Server) ensureLANDropTable() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS lan_posts (
			id TEXT PRIMARY KEY,
			author TEXT NOT NULL DEFAULT 'Guest',
			category TEXT NOT NULL DEFAULT 'Note',
			message TEXT NOT NULL DEFAULT '',
			file_name TEXT NOT NULL DEFAULT '',
			file_rel TEXT NOT NULL DEFAULT '',
			file_size INTEGER NOT NULL DEFAULT 0,
			remote_addr TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_lan_posts_created ON lan_posts(created_at DESC);
	`)
}

func (s *Server) listLANShareBaseURLs() []string {
	settings := s.fetchSettings()
	port := strings.TrimSpace(settings["port"])
	if port == "" {
		port = "8080"
	}
	scheme := "http"
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return []string{scheme + "://localhost:" + port}
	}
	seen := make(map[string]bool)
	var out []string
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil {
			continue
		}
		// Skip link-local 169.254.x.x
		if v4[0] == 169 && v4[1] == 254 {
			continue
		}
		u := fmt.Sprintf("%s://%s:%s", scheme, v4.String(), port)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		out = append(out, scheme+"://localhost:"+port)
	}
	return out
}



func sanitizeLANDropFilename(raw string) string {
	base := filepath.Base(strings.TrimSpace(raw))
	if base == "" || base == "." || base == ".." {
		return "upload.bin"
	}
	var sb strings.Builder
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == ' ':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	res := strings.TrimSpace(sb.String())
	if res == "" || res == "." || res == ".." {
		return "upload.bin"
	}
	return res
}

// ---------------------------------------------------------------------------
// Feature #35: Offline Field & Reference Calculators (/tools)
// ---------------------------------------------------------------------------

func (s *Server) handleToolsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	data := PageData{
		Title:        "Field Calculators",
		ActiveNav:    "tools",
		SessionToken: s.sessionStart.Format(time.RFC3339),
	}
	s.render(w, r, "tools.html", data)
}

// ---------------------------------------------------------------------------
// Feature #41: Local Bulletin Board / LAN Drop (/lan-drop)
// ---------------------------------------------------------------------------

func parsePostTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func formatPostAge(postTime, now time.Time, downtime system.DowntimeInfo) string {
	if postTime.IsZero() {
		return "now"
	}
	elapsed := now.Sub(postTime)
	if elapsed < 0 {
		elapsed = 0
	}
	// If the post predates the current startup, guarantee elapsed reflects at least the recorded offline downtime.
	if downtime.HasPrevious && downtime.Downtime > 0 && downtime.LastStartedAt != "" {
		if startedAt := parsePostTimestamp(downtime.LastStartedAt); !startedAt.IsZero() && !postTime.After(startedAt) {
			if elapsed < downtime.Downtime {
				elapsed = downtime.Downtime
			}
		}
	}
	mins := int(elapsed.Minutes())
	if mins < 2 {
		return "now"
	}
	if mins <= 59 {
		return fmt.Sprintf("%dm ago", mins)
	}
	hours := int(elapsed.Hours())
	if hours < 24 {
		return fmt.Sprintf("%dh ago", hours)
	}
	days := int(elapsed.Hours() / 24)
	return fmt.Sprintf("%dd ago", days)
}

func (s *Server) fetchLANDropPosts(limit int) []LANDropPostView {
	if s.db == nil {
		return nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	// Query downtime BEFORE opening rows so single-connection SQLite (SetMaxOpenConns(1)) never deadlocks.
	now := time.Now()
	downtime := system.GetDowntimeInfo(context.Background(), s.db)

	rows, err := s.db.Query(`
		SELECT id, author, category, message, file_name, file_rel, file_size, remote_addr, created_at
		FROM lan_posts
		ORDER BY rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var posts []LANDropPostView
	for rows.Next() {
		var p LANDropPostView
		var fileRel, rawTS string
		var fileSize int64
		if err := rows.Scan(&p.ID, &p.Author, &p.Category, &p.Message, &p.FileName, &fileRel, &fileSize, &p.RemoteAddr, &rawTS); err != nil {
			continue
		}
		if p.RemoteAddr != "" {
			p.RemoteAddr = displayClientIP(p.RemoteAddr)
		}
		if t := parsePostTimestamp(rawTS); !t.IsZero() {
			p.CreatedAt = t.Local().Format("2006-01-02 15:04:05")
			p.CreatedAtUnix = t.Unix()
			p.AgeLabel = formatPostAge(t, now, downtime)
		} else {
			p.CreatedAt = rawTS
			p.AgeLabel = "now"
		}
		if fileRel != "" {
			p.FileURL = "/api/lan-drop/file/" + url.PathEscape(p.ID)
			p.FileSize = formatHumanBytes(fileSize)
		}
		posts = append(posts, p)
	}
	return posts
}

type lanClientRecord struct {
	Addr     string
	Device   string
	LastSeen time.Time
}

func clientHostFromReq(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return normalizeClientIP(host)
}

func detectDeviceKind(ua string) string {
	low := strings.ToLower(ua)
	switch {
	case strings.Contains(low, "iphone"):
		return "iPhone"
	case strings.Contains(low, "ipad"):
		return "iPad"
	case strings.Contains(low, "android"):
		return "Android"
	case strings.Contains(low, "windows"):
		return "Windows"
	case strings.Contains(low, "macintosh") || strings.Contains(low, "mac os"):
		return "Mac"
	case strings.Contains(low, "linux"):
		return "Linux"
	default:
		return "Device"
	}
}

func primaryHostLANIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallback10, fallback172, fallbackOther string
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil || (v4[0] == 169 && v4[1] == 254) {
			continue
		}
		s := v4.String()
		switch {
		case v4[0] == 192 && v4[1] == 168:
			return s
		case v4[0] == 10 && fallback10 == "":
			fallback10 = s
		case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31 && fallback172 == "":
			fallback172 = s
		case fallbackOther == "":
			fallbackOther = s
		}
	}
	if fallback10 != "" {
		return fallback10
	}
	if fallback172 != "" {
		return fallback172
	}
	return fallbackOther
}

func displayClientIP(raw string) string {
	ip := normalizeClientIP(raw)
	if ip == "" {
		return ""
	}
	if ip == "::1" || ip == "127.0.0.1" || ip == "localhost" {
		if lan := primaryHostLANIPv4(); lan != "" {
			return lan
		}
		return "127.0.0.1"
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		if v4 := parsed.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ip
}

func isLoopbackAddr(addr string) bool {
	if addr == "" || addr == "127.0.0.1" || addr == "::1" || addr == "localhost" {
		return true
	}
	if lan := primaryHostLANIPv4(); lan != "" && addr == lan {
		return true
	}
	return false
}

func (s *Server) trackLANClient(r *http.Request) {
	addr := displayClientIP(clientHostFromReq(r))
	if addr == "" {
		return
	}
	now := time.Now()
	needDB := true
	if prevAny, ok := s.lanClients.Load(addr); ok {
		if prev, ok2 := prevAny.(lanClientRecord); ok2 && now.Sub(prev.LastSeen) < 30*time.Second {
			needDB = false
		}
	}
	s.lanClients.Store(addr, lanClientRecord{
		Addr:     addr,
		Device:   detectDeviceKind(r.UserAgent()),
		LastSeen: now,
	})
	if needDB && s.db != nil {
		nowStr := now.Format("2006-01-02 15:04:05")
		_, _ = s.db.Exec(`
			INSERT INTO lan_clients (ip, first_seen, last_seen)
			VALUES (?, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET last_seen = excluded.last_seen
		`, addr, nowStr, nowStr)
	}
}

func (s *Server) getLANClient(ip string) LANClientView {
	out := LANClientView{IP: ip}
	if s.db == nil || ip == "" {
		return out
	}
	var canRename, banned, isAdmin int
	_ = s.db.QueryRow(`
		SELECT ip, COALESCE(assigned_name, ''), can_rename, banned, COALESCE(is_admin, 0), COALESCE(blocked_features, ''), COALESCE(first_seen, ''), COALESCE(last_seen, '')
		FROM lan_clients WHERE ip = ?
	`, ip).Scan(&out.IP, &out.AssignedName, &canRename, &banned, &isAdmin, &out.BlockedFeatures, &out.FirstSeen, &out.LastSeen)
	out.CanRename = canRename == 1
	out.Banned = banned == 1
	out.IsAdmin = isAdmin == 1
	out.BlockedCount = len(parseBlockedFeatures(out.BlockedFeatures))
	hostIP := displayClientIP("127.0.0.1")
	out.IsHostIP = out.IP == hostIP || out.IP == "127.0.0.1" || out.IP == "::1"
	return out
}

func (s *Server) listAllLANClients() []LANClientView {
	if s.db == nil {
		return nil
	}
	hostIP := displayClientIP("127.0.0.1")
	rows, err := s.db.Query(`
		SELECT ip, COALESCE(assigned_name, ''), can_rename, banned, COALESCE(is_admin, 0), COALESCE(blocked_features, ''), COALESCE(first_seen, ''), COALESCE(last_seen, '')
		FROM lan_clients
		ORDER BY last_seen DESC, ip ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LANClientView
	for rows.Next() {
		var c LANClientView
		var canRename, banned, isAdmin int
		if rows.Scan(&c.IP, &c.AssignedName, &canRename, &banned, &isAdmin, &c.BlockedFeatures, &c.FirstSeen, &c.LastSeen) == nil {
			c.CanRename = canRename == 1
			c.Banned = banned == 1
			c.IsAdmin = isAdmin == 1
			c.BlockedCount = len(parseBlockedFeatures(c.BlockedFeatures))
			c.IsHostIP = c.IP == hostIP || c.IP == "127.0.0.1" || c.IP == "::1"
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) buildConnectedDevices(posts []LANDropPostView) []LANDropDeviceView {
	byAddr := make(map[string]*LANDropDeviceView)
	ensure := func(addr string) *LANDropDeviceView {
		if d, ok := byAddr[addr]; ok {
			return d
		}
		remote := !isLoopbackAddr(addr)
		lbl := addr
		if !remote {
			lbl = "Host (" + addr + ")"
		}
		d := &LANDropDeviceView{
			Addr:     addr,
			Label:    lbl,
			IsRemote: remote,
		}
		byAddr[addr] = d
		return d
	}

	now := time.Now()
	s.lanClients.Range(func(_, val any) bool {
		rec, ok := val.(lanClientRecord)
		if !ok || now.Sub(rec.LastSeen) > 30*time.Minute {
			return true
		}
		d := ensure(rec.Addr)
		d.Online = now.Sub(rec.LastSeen) <= 5*time.Minute
		d.LastSeen = rec.LastSeen.Format("15:04:05")
		if d.IsRemote && rec.Device != "" {
			d.Label = rec.Device + " Â· " + rec.Addr
		} else if !d.IsRemote {
			d.Label = "Host (" + rec.Device + ")"
		}
		return true
	})

	for _, p := range posts {
		addr := strings.TrimSpace(p.RemoteAddr)
		if addr == "" {
			continue
		}
		d := ensure(addr)
		d.PostCount++
		if d.IsRemote && p.Author != "" && p.Author != "Guest" && !strings.Contains(d.Label, p.Author) {
			d.Label = p.Author + " (" + addr + ")"
		}
	}

	out := make([]LANDropDeviceView, 0, len(byAddr))
	for _, d := range byAddr {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsRemote != out[j].IsRemote {
			return out[i].IsRemote
		}
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		if out[i].PostCount != out[j].PostCount {
			return out[i].PostCount > out[j].PostCount
		}
		return out[i].Addr < out[j].Addr
	})
	return out
}

func (s *Server) handleLANDropPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.trackLANClient(r)
	enabled := s.isSettingEnabled("lan_drop_enabled", true)
	var posts []LANDropPostView
	var devices []LANDropDeviceView
	var clients []LANClientView
	if enabled {
		posts = s.fetchLANDropPosts(500)
		devices = s.buildConnectedDevices(posts)
		if s.isAdminRequest(r) {
			clients = s.listAllLANClients()
		}
	}
	clientIP := displayClientIP(clientHostFromReq(r))
	me := s.getLANClient(clientIP)
	downtime := system.GetDowntimeInfo(r.Context(), s.db)
	var lastStartedUnix int64
	if downtime.LastStartedAt != "" {
		if t := parsePostTimestamp(downtime.LastStartedAt); !t.IsZero() {
			lastStartedUnix = t.Unix()
		}
	}
	data := PageData{
		Title:            "LAN Drop & Bulletin Board",
		ActiveNav:        "lan-drop",
		LANDropEnabled:   enabled,
		LANDropPosts:     posts,
		ConnectedDevices: devices,
		LANClients:       clients,
		ClientAuthor:     me.AssignedName,
		ClientLocked:     me.AssignedName != "" && !me.CanRename,
		ClientCanRename:  me.CanRename,
		ClientBanned:     me.Banned,
		LastDowntimeSec:  int64(downtime.Downtime.Seconds()),
		LastStartedUnix:  lastStartedUnix,
		Settings:         s.fetchSettings(),
		FlashMsg:         strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashErr:         strings.TrimSpace(r.URL.Query().Get("err")),
	}
	s.render(w, r, "lan_drop.html", data)
}

func (s *Server) handleAPILANDropPosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.trackLANClient(r)
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "enabled": false, "error": "LAN Drop is disabled in Settings."})
		return
	}
	allPosts := s.fetchLANDropPosts(500)
	devices := s.buildConnectedDevices(allPosts)
	filterDev := strings.TrimSpace(r.URL.Query().Get("device"))
	posts := allPosts
	if filterDev == "remote" {
		posts = make([]LANDropPostView, 0)
		for _, p := range allPosts {
			if !isLoopbackAddr(strings.TrimSpace(p.RemoteAddr)) {
				posts = append(posts, p)
			}
		}
	} else if filterDev != "" {
		posts = make([]LANDropPostView, 0)
		for _, p := range allPosts {
			if strings.TrimSpace(p.RemoteAddr) == filterDev {
				posts = append(posts, p)
			}
		}
	}
	if posts == nil {
		posts = []LANDropPostView{}
	}
	me := s.getLANClient(displayClientIP(clientHostFromReq(r)))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"enabled":    true,
		"posts":      posts,
		"devices":    devices,
		"me":         me,
		"server_now": time.Now().Unix(),
	})
}

func (s *Server) handleAPILANDropPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	wantJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") || r.URL.Query().Get("ajax") == "1"
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		if wantJSON {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "LAN Drop is disabled in Settings."})
		} else {
			http.Error(w, "LAN Drop is disabled in Settings.", http.StatusForbidden)
		}
		return
	}
	if s.db == nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	s.trackLANClient(r)
	s.ensureLANDropTable()

	remoteHost := displayClientIP(clientHostFromReq(r))
	clientInfo := s.getLANClient(remoteHost)
	if clientInfo.Banned {
		if wantJSON {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "You have been banned from posting by the host."})
		} else {
			http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("You have been banned from posting by the host."), http.StatusSeeOther)
		}
		return
	}

	const maxUploadBytes = 256 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var author, category, message string
	var fileName, fileRel string
	var fileSize int64

	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			if wantJSON {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid upload: " + err.Error()})
			} else {
				http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("Invalid upload: "+err.Error()), http.StatusSeeOther)
			}
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		author = r.FormValue("author")
		category = r.FormValue("category")
		message = r.FormValue("message")

		if fh, hdr, ferr := r.FormFile("file"); ferr == nil && hdr != nil {
			defer fh.Close()
			if s.dataDir == "" {
				http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
				return
			}
			dropDir := filepath.Join(s.dataDir, "landrop")
			if mkErr := os.MkdirAll(dropDir, 0o755); mkErr != nil {
				http.Error(w, "failed to prepare drop dir", http.StatusInternalServerError)
				return
			}
			fileName = sanitizeLANDropFilename(hdr.Filename)
			storedName := randomHex(8) + "_" + fileName
			destPath := filepath.Join(dropDir, storedName)
			dst, cerr := os.Create(destPath)
			if cerr != nil {
				http.Error(w, "failed to save uploaded file", http.StatusInternalServerError)
				return
			}
			nWritten, cpyErr := io.Copy(dst, fh)
			_ = dst.Close()
			if cpyErr != nil {
				_ = os.Remove(destPath)
				http.Error(w, "failed to write uploaded file", http.StatusInternalServerError)
				return
			}
			fileRel = storedName
			fileSize = nWritten
		}
	} else {
		_ = r.ParseForm()
		author = r.FormValue("author")
		category = r.FormValue("category")
		message = r.FormValue("message")
	}

	author = strings.TrimSpace(author)
	if len(author) > 64 {
		author = author[:64]
	}
	if clientInfo.AssignedName != "" && !clientInfo.CanRename {
		author = clientInfo.AssignedName
	} else if author == "" {
		if clientInfo.AssignedName != "" {
			author = clientInfo.AssignedName
		} else {
			author = "Guest"
		}
	}
	category = strings.TrimSpace(category)
	switch strings.ToLower(category) {
	case "alert":
		category = "Alert"
	case "question":
		category = "Question"
	case "file":
		category = "File"
	default:
		if fileRel != "" && strings.TrimSpace(category) == "" {
			category = "File"
		} else {
			category = "Note"
		}
	}
	message = strings.TrimSpace(message)
	if len(message) > 10000 {
		message = message[:10000]
	}
	if message == "" && fileRel == "" {
		if wantJSON {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Enter a message or attach a file."})
		} else {
			http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("Enter a message or attach a file."), http.StatusSeeOther)
		}
		return
	}

	id := randomHex(8)
	now := time.Now()
	nowRFC := now.Format(time.RFC3339)
	nowDisplay := now.Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`
		INSERT INTO lan_posts (id, author, category, message, file_name, file_rel, file_size, remote_addr, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, author, category, message, fileName, fileRel, fileSize, remoteHost, nowRFC); err != nil {
		http.Error(w, "failed to save post: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if remoteHost != "" && author != "Guest" && (clientInfo.AssignedName == "" || clientInfo.CanRename) {
		_, _ = s.db.Exec(`
			INSERT INTO lan_clients (ip, assigned_name, can_rename, first_seen, last_seen)
			VALUES (?, ?, 0, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET assigned_name = excluded.assigned_name, can_rename = 0, last_seen = excluded.last_seen
		`, remoteHost, author, nowDisplay, nowDisplay)
		if clientInfo.CanRename {
			_, _ = s.db.Exec(`UPDATE lan_posts SET author = ? WHERE remote_addr = ?`, author, remoteHost)
		}
	}

	if wantJSON {
		post := LANDropPostView{
			ID:            id,
			Author:        author,
			Category:      category,
			Message:       message,
			FileName:      fileName,
			RemoteAddr:    remoteHost,
			CreatedAt:     nowDisplay,
			CreatedAtUnix: now.Unix(),
			AgeLabel:      "now",
		}
		if fileRel != "" {
			post.FileURL = "/api/lan-drop/file/" + url.PathEscape(id)
			post.FileSize = formatHumanBytes(fileSize)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "post": post})
		return
	}
	http.Redirect(w, r, "/lan-drop?msg="+url.QueryEscape("Posted to LAN board."), http.StatusSeeOther)
}

func (s *Server) handleAPILANDropHostRename(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) > 64 {
		name = name[:64]
	}
	if ip == "" || name == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Enter both an IP address and a new name.")
		return
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, assigned_name, can_rename, first_seen, last_seen)
		VALUES (?, ?, 0, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET assigned_name = excluded.assigned_name, can_rename = 0
	`, ip, name, nowDisplay, nowDisplay)
	_, _ = s.db.Exec(`UPDATE lan_posts SET author = ? WHERE remote_addr = ?`, name, ip)
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Renamed %s to %s.", ip, name))
}

func (s *Server) handleAPILANDropHostAllowRename(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Missing client IP.")
		return
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, can_rename, first_seen, last_seen)
		VALUES (?, 1, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET can_rename = 1
	`, ip, nowDisplay, nowDisplay)
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("%s can change their name on their next post.", ip))
}

func (s *Server) handleAPILANDropHostBan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Missing client IP.")
		return
	}
	banVal := 0
	if strings.TrimSpace(r.FormValue("banned")) == "1" {
		banVal = 1
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, banned, first_seen, last_seen)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET banned = excluded.banned
	`, ip, banVal, nowDisplay, nowDisplay)
	if banVal == 1 {
		redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Banned %s from posting.", ip))
		return
	}
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Unbanned %s.", ip))
}

func (s *Server) handleAPILANClientAdmin(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := displayClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/system", "err", "Missing client IP.")
		return
	}
	hostIP := displayClientIP("127.0.0.1")
	if ip == hostIP || ip == "127.0.0.1" || ip == "::1" {
		redirectWithQuery(w, r, "/system", "err", "Cannot modify admin status for the physical host.")
		return
	}
	adminVal := 0
	if strings.TrimSpace(r.FormValue("is_admin")) == "1" {
		adminVal = 1
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, is_admin, first_seen, last_seen)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET is_admin = excluded.is_admin
	`, ip, adminVal, nowDisplay, nowDisplay)
	if adminVal == 1 {
		redirectWithQuery(w, r, "/system", "msg", fmt.Sprintf("Granted admin access to %s.", ip))
		return
	}
	redirectWithQuery(w, r, "/system", "msg", fmt.Sprintf("Revoked admin access from %s.", ip))
}

func (s *Server) handleAPILANDropDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "LAN Drop is disabled in Settings."})
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	if id == "" || s.db == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing post id"})
		return
	}
	var fileRel string
	_ = s.db.QueryRow(`SELECT file_rel FROM lan_posts WHERE id = ?`, id).Scan(&fileRel)
	_, _ = s.db.Exec(`DELETE FROM lan_posts WHERE id = ?`, id)
	if fileRel != "" && s.dataDir != "" {
		safeBase := filepath.Base(fileRel)
		if safeBase != "" && safeBase != "." && safeBase != ".." {
			_ = os.Remove(filepath.Join(s.dataDir, "landrop", safeBase))
		}
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") || r.URL.Query().Get("ajax") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	http.Redirect(w, r, "/lan-drop", http.StatusSeeOther)
}

func (s *Server) handleAPILANDropFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		http.Error(w, "LAN Drop is disabled in Settings.", http.StatusForbidden)
		return
	}
	id := filepath.Base(strings.TrimPrefix(r.URL.Path, "/api/lan-drop/file/"))
	if id == "" || id == "." || id == ".." || s.db == nil || s.dataDir == "" {
		http.NotFound(w, r)
		return
	}
	var fileName, fileRel string
	if err := s.db.QueryRow(`SELECT file_name, file_rel FROM lan_posts WHERE id = ?`, id).Scan(&fileName, &fileRel); err != nil || fileRel == "" {
		http.NotFound(w, r)
		return
	}
	fullPath := filepath.Join(s.dataDir, "landrop", filepath.Base(fileRel))
	if _, err := os.Stat(fullPath); err != nil {
		http.NotFound(w, r)
		return
	}
	dispName := sanitizeLANDropFilename(fileName)
	if r.URL.Query().Get("preview") == "1" {
		s.serveLANDropImagePreview(w, r, fullPath, dispName)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
	http.ServeFile(w, r, fullPath)
}

func (s *Server) serveLANDropImagePreview(w http.ResponseWriter, r *http.Request, fullPath, dispName string) {
	ext := strings.ToLower(filepath.Ext(dispName))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(fullPath))
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".avif":
	default:
		http.Error(w, "Not an image", http.StatusUnsupportedMediaType)
		return
	}

	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	// Check image dimensions before decoding to prevent decompression-bomb OOM (cap at 25 MP).
	cfg, _, cfgErr := image.DecodeConfig(f)
	_, _ = f.Seek(0, io.SeekStart)
	var src image.Image
	var decErr error
	if cfgErr == nil && int64(cfg.Width)*int64(cfg.Height) <= 25_000_000 {
		src, _, decErr = image.Decode(f)
	} else {
		decErr = fmt.Errorf("skip full decode")
	}
	if decErr != nil {
		// Sandboxed fallback for browser-native formats not decoded by Go stdlib (e.g. .webp/.avif).
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.ServeFile(w, r, fullPath)
		return
	}

	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	const maxW = 480
	dst := src
	if srcW > maxW && srcH > 0 {
		dstW := maxW
		dstH := (srcH * dstW) / srcW
		if dstH < 1 {
			dstH = 1
		}
		scaled := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + (y*srcH)/dstH
			for x := 0; x < dstW; x++ {
				sx := b.Min.X + (x*srcW)/dstW
				scaled.Set(x, y, src.At(sx, sy))
			}
		}
		dst = scaled
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = jpeg.Encode(w, dst, &jpeg.Options{Quality: 72})
}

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
		Title:   dev + " â€” OPDS Catalog",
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
		Title:   s.opdsDeviceName() + " â€” E-Books & PDFs",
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
				Title:   fmt.Sprintf("%s â€” %s", rec.title, stem),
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
		Title:   s.opdsDeviceName() + " â€” All Books & Documents",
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
		Title:   s.opdsDeviceName() + " â€” ZIM Libraries",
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
					Title:   fmt.Sprintf("%s â€” %s", rec.title, stem),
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
		Title:   fmt.Sprintf("Search: %s â€” %s", q, s.opdsDeviceName()),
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

type searchCandidate struct {
	Category string
	Title    string
	Subtitle string
	Extra    string // searchable metadata (keywords, filename, snippet)
	URL      string
	Bonus    int // tie-breaker preference (e.g. local/installed over downloadable)
}

var commonSearchVocabulary = []string{
	"wikipedia", "wikibooks", "wikimed", "calculator", "calculators", "graphing",
	"dosage", "solar", "battery", "radio", "antenna", "wavelength", "coordinates",
	"bearing", "converter", "celestial", "constellation", "bulletin", "remedy",
	"remedies", "medicine", "medical", "ibuprofen", "acetaminophen", "amoxicillin",
	"aspirin", "bandage", "tourniquet", "dehydration", "hypothermia", "burn",
	"fever", "shelter", "water", "mesh", "meshtastic", "lora", "waypoint", "maps",
}

func tokenizeSearchTerms(raw string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(raw) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func levenshteinMax(a, b string, maxDist int) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la-lb > maxDist || lb-la > maxDist {
		return maxDist + 1
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := prev[j] + 1
			if curr[j-1]+1 < v {
				v = curr[j-1] + 1
			}
			if prev[j-1]+cost < v {
				v = prev[j-1] + cost
			}
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > maxDist {
			return maxDist + 1
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func (s *Server) collectGlobalSearchCandidates(ctx context.Context, rawQuery string) []searchCandidate {
	var out []searchCandidate

	// 1. Library item titles & metadata ONLY (never reads content inside files)
	for _, it := range s.scanDiskLibraryItems("", "") {
		out = append(out, searchCandidate{
			Category: "Library",
			Title:    it.Title,
			Subtitle: strings.TrimSpace(it.Category + " · " + it.Size),
			Extra:    it.FileName + " " + it.Category,
			URL:      it.OpenURL,
			Bonus:    10,
		})
	}

	// 2. Calculators (/tools?calc=...)
	for _, c := range []searchCandidate{
		{Category: "Calculator", Title: "Graphing Calculator", Subtitle: "Plots equations, integrals, derivatives & tables", Extra: "graph math algebra sin cos tan derivative integral plot curve equation", URL: "/tools?calc=graph", Bonus: 12},
		{Category: "Calculator", Title: "Dosage Calculator", Subtitle: "Weight-based mg/kg medication dosing helper", Extra: "dose medicine pill mg kg weight pediatric tablet liquid suspension", URL: "/tools?calc=dosage", Bonus: 12},
		{Category: "Calculator", Title: "Solar & Battery Runtime", Subtitle: "Battery Wh, inverter efficiency & panel recharge estimator", Extra: "power watts amps volts lifepo4 lead acid runtime inverter backup", URL: "/tools?calc=solar", Bonus: 12},
		{Category: "Calculator", Title: "Radio & Antenna Length", Subtitle: "Frequency, wavelength, half-wave dipole & whip length", Extra: "rf mhz ham gmrs frs cb murs vhf uhf dipole antenna wavelength", URL: "/tools?calc=radio", Bonus: 12},
		{Category: "Calculator", Title: "Coordinates & Bearing", Subtitle: "Decimal degrees, DMS, UTM & great-circle bearing", Extra: "gps lat lng latitude longitude utm compass azimuth distance bearing navigation", URL: "/tools?calc=coords", Bonus: 12},
		{Category: "Calculator", Title: "Unit Converter", Subtitle: "Temperature, weight, volume, distance, speed & pressure", Extra: "convert fahrenheit celsius miles kilometers pounds grams liters gallons psi bar", URL: "/tools?calc=units", Bonus: 12},
		{Category: "Calculator", Title: "Celestial & Star Tracker", Subtitle: "Live sky dome, Sun, Moon phase, planets & compass", Extra: "sky stars constellations moon sun planets astronomy ephemeris night compass", URL: "/tools?calc=celestial", Bonus: 12},
	} {
		out = append(out, c)
	}

	// 3. Maps: installed archives + saved pins + downloadable countries & US states
	installedStems := make(map[string]bool)
	if entries, err := os.ReadDir(filepath.Join(s.dataDir, "maps")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".pmtiles") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			installedStems[strings.ToLower(stem)] = true
			out = append(out, searchCandidate{
				Category: "Map",
				Title:    formatMapArchiveTitle(stem),
				Subtitle: "Installed offline vector map",
				Extra:    stem + " map tiles offline",
				URL:      "/maps?place=" + url.QueryEscape(stem),
				Bonus:    15,
			})
		}
	}
	for _, pin := range s.listMapPins() {
		out = append(out, searchCandidate{
			Category: "Map Pin",
			Title:    pin.Title,
			Subtitle: fmt.Sprintf("%s (%.4f, %.4f)", pin.Category, pin.Lat, pin.Lng),
			Extra:    pin.Category + " " + pin.Note + " waypoint pin map",
			URL:      fmt.Sprintf("/maps?lat=%f&lng=%f&zoom=14", pin.Lat, pin.Lng),
			Bonus:    12,
		})
	}
	for _, opt := range kiwix.GetCountryMapOptions() {
		if installedStems[strings.ToLower(opt.Slug)] {
			continue
		}
		out = append(out, searchCandidate{
			Category: "Map Download",
			Title:    opt.Name,
			Subtitle: opt.Region + " · " + opt.SizeEstimate + " (available to download)",
			Extra:    opt.Slug + " " + opt.Region + " map pmtiles",
			URL:      "/maps#extract-maps",
		})
	}
	for _, st := range kiwix.GetAllUSStateMaps() {
		if installedStems[strings.ToLower(st.ID)] || installedStems[strings.ToLower(st.ID)+"_2025-12"] {
			continue
		}
		out = append(out, searchCandidate{
			Category: "Map Download",
			Title:    st.Title + " Map (z0-15)",
			Subtitle: fmt.Sprintf("US State · ~%d MB (available to download)", st.SizeMB),
			Extra:    st.ID + " state us map pmtiles",
			URL:      "/maps#extract-maps",
		})
	}

	// 4. Remedies (/field-guide)
	if guide, err := fieldguide.LoadGuide(); err == nil && guide != nil {
		for _, r := range guide.Remedies {
			conds := strings.Join(r.Conditions, " ")
			names := strings.Join(r.CommonNames, ", ")
			sub := r.Kind
			if names != "" {
				sub = names + " · " + r.Kind
			}
			out = append(out, searchCandidate{
				Category: "Remedy",
				Title:    r.Name,
				Subtitle: sub,
				Extra:    names + " " + conds + " " + r.Uses,
				URL:      "/field-guide?q=" + url.QueryEscape(r.Name),
				Bonus:    8,
			})
		}
	}

	// 5. Mesh Nodes (/mesh)
	for _, n := range s.listMeshNodes() {
		title := n.LongName
		if title == "" {
			title = n.ShortName
		}
		if title == "" {
			title = n.NodeID
		}
		out = append(out, searchCandidate{
			Category: "Mesh Node",
			Title:    title,
			Subtitle: strings.TrimSpace(n.ShortName + " · " + n.Protocol + " · " + n.NodeID),
			Extra:    n.NodeID + " " + n.ShortName + " " + n.Hardware + " " + n.Protocol + " lora mesh",
			URL:      "/mesh",
			Bonus:    10,
		})
	}

	// 6. Bulletin Entries (/lan-drop)
	if s.isSettingEnabled("lan_drop_enabled", true) {
		for _, p := range s.fetchLANDropPosts(120) {
			title := strings.TrimSpace(p.Message)
			if title == "" {
				title = p.FileName
			}
			if len([]rune(title)) > 72 {
				title = string([]rune(title)[:72]) + "..."
			}
			if title == "" {
				continue
			}
			out = append(out, searchCandidate{
				Category: "Bulletin",
				Title:    title,
				Subtitle: p.Category + " by " + p.Author + " · " + p.CreatedAt,
				Extra:    p.Author + " " + p.Category + " " + p.Message + " " + p.FileName + " bulletin lan drop",
				URL:      "/lan-drop",
				Bonus:    8,
			})
		}
	}

	// 7. AI Chat Sessions (/ask?session=...)
	if s.db != nil {
		if err := ai.EnsureChatSchema(ctx, s.db); err == nil {
			rows, qErr := s.db.QueryContext(ctx, `
				SELECT s.id, s.title, COALESCE((SELECT m.content FROM ai_chat_messages m WHERE m.session_id = s.id AND m.role = 'user' ORDER BY m.id ASC LIMIT 1), '')
				FROM ai_chat_sessions s
				ORDER BY s.pinned DESC, s.updated_at DESC
				LIMIT 80
			`)
			if qErr == nil {
				defer rows.Close()
				for rows.Next() {
					var id, title, firstPrompt string
					if rows.Scan(&id, &title, &firstPrompt) == nil {
						if len([]rune(firstPrompt)) > 90 {
							firstPrompt = string([]rune(firstPrompt)[:90]) + "..."
						}
						out = append(out, searchCandidate{
							Category: "AI Chat",
							Title:    title,
							Subtitle: firstPrompt,
							Extra:    firstPrompt + " ai chat ask",
							URL:      "/ask?session=" + url.QueryEscape(id),
							Bonus:    9,
						})
					}
				}
			}
		}
	}

	// 8. Drug Labels (data/druglabels/druglabels.db)
	dlPath := filepath.Join(s.dataDir, "druglabels", "druglabels.db")
	if _, err := os.Stat(dlPath); err == nil {
		dlRunning := false
		if s.db != nil {
			var st string
			if s.db.QueryRow(`SELECT status FROM app_states WHERE id = 'druglabels'`).Scan(&st) == nil && st == "running" {
				dlRunning = true
			}
		}
		if dlDB, oErr := sql.Open("sqlite", dlPath+"?mode=ro&_busy_timeout=500"); oErr == nil {
			defer dlDB.Close()
			rows, dErr := dlDB.QueryContext(ctx, `
				SELECT COALESCE(brand_name,''), COALESCE(generic_name,''), COALESCE(imprint,'')
				FROM labels
				WHERE brand_name != '' OR generic_name != ''
				LIMIT 2500
			`)
			// shortcut: scans up to 2500 label headers for fuzzy vocabulary + fast in-process filtering; switch to FTS prefix if druglabels.db grows past 100k rows.
			if dErr == nil {
				defer rows.Close()
				seenDrug := make(map[string]bool)
				for rows.Next() {
					var brand, generic, imprint string
					if rows.Scan(&brand, &generic, &imprint) != nil {
						continue
					}
					title := strings.TrimSpace(brand)
					if title == "" {
						title = strings.TrimSpace(generic)
					}
					if title == "" {
						continue
					}
					key := strings.ToLower(title + "|" + generic)
					if seenDrug[key] {
						continue
					}
					seenDrug[key] = true
					sub := "FDA Drug Label"
					if generic != "" && !strings.EqualFold(title, generic) {
						sub = "Generic: " + generic
					}
					if imprint != "" {
						sub += " · Imprint: " + imprint
					}
					link := "/ask?q=" + url.QueryEscape(title+" dosage and warnings")
					if dlRunning {
						link = "/a/druglabels/?q=" + url.QueryEscape(title)
					}
					out = append(out, searchCandidate{
						Category: "Drug Label",
						Title:    title,
						Subtitle: sub,
						Extra:    brand + " " + generic + " " + imprint,
						URL:      link,
						Bonus:    9,
					})
				}
			}
		}
		_ = rawQuery
	}

	return out
}

func scoreCandidateMatch(rawQuery string, qTokens []string, c searchCandidate) int {
	if len(qTokens) == 0 {
		return 0
	}
	qLower := strings.ToLower(strings.TrimSpace(rawQuery))
	titleLow := strings.ToLower(c.Title)
	extraLow := strings.ToLower(c.Subtitle + " " + c.Extra)
	titleWords := tokenizeSearchTerms(c.Title)
	allWords := append(titleWords, tokenizeSearchTerms(extraLow)...)

	score := 0
	if titleLow == qLower {
		score += 140
	} else if strings.HasPrefix(titleLow, qLower) {
		score += 95
	} else if strings.Contains(titleLow, qLower) {
		score += 70
	}

	matchedTokens := 0
	for _, qt := range qTokens {
		if strings.Contains(titleLow, qt) {
			matchedTokens++
			score += 35
			continue
		}
		if strings.Contains(extraLow, qt) {
			matchedTokens++
			score += 26
			continue
		}
		// Require tight single-word similarity when substring isn't present.
		if len([]rune(qt)) >= 4 {
			maxD := 1
			if len([]rune(qt)) >= 6 {
				maxD = 2
			}
			bestDist := maxD + 1
			for _, w := range allWords {
				if d := levenshteinMax(qt, w, maxD); d < bestDist {
					bestDist = d
				}
			}
			if bestDist <= maxD {
				matchedTokens++
				score += 22 - bestDist*6
			}
		}
	}

	// Only return items where every meaningful query token matches (or strongly matches similar terms).
	if matchedTokens < len(qTokens) {
		return 0
	}
	return score + c.Bonus
}

func runCandidateSearch(rawQuery string, candidates []searchCandidate) []GlobalSearchResult {
	tokens := tokenizeSearchTerms(rawQuery)
	if len(tokens) == 0 {
		return nil
	}
	var scored []GlobalSearchResult
	for _, c := range candidates {
		if sc := scoreCandidateMatch(rawQuery, tokens, c); sc > 0 {
			scored = append(scored, GlobalSearchResult{
				Title:    c.Title,
				Category: c.Category,
				Subtitle: c.Subtitle,
				URL:      c.URL,
				Score:    sc,
			})
		}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		return strings.ToLower(scored[i].Title) < strings.ToLower(scored[j].Title)
	})

	catCounts := make(map[string]int)
	var final []GlobalSearchResult
	for _, r := range scored {
		if catCounts[r.Category] >= 4 {
			continue
		}
		catCounts[r.Category]++
		final = append(final, r)
		if len(final) >= 25 {
			break
		}
	}
	return final
}

func autocorrectSearchQuery(rawQuery string, candidates []searchCandidate) string {
	tokens := tokenizeSearchTerms(rawQuery)
	if len(tokens) == 0 {
		return ""
	}
	vocab := make(map[string]bool, 512)
	for _, w := range commonSearchVocabulary {
		vocab[w] = true
	}
	for _, c := range candidates {
		for _, w := range tokenizeSearchTerms(c.Title + " " + c.Extra) {
			if len([]rune(w)) >= 3 {
				vocab[w] = true
			}
		}
	}

	corrected := make([]string, len(tokens))
	changed := false
	for i, qt := range tokens {
		corrected[i] = qt
		if vocab[qt] || len([]rune(qt)) < 4 {
			continue
		}
		// Skip autocorrect if token is already a prefix of an indexed word.
		hasPrefix := false
		for w := range vocab {
			if strings.HasPrefix(w, qt) {
				hasPrefix = true
				break
			}
		}
		if hasPrefix {
			continue
		}
		maxD := 1
		if len([]rune(qt)) >= 6 {
			maxD = 2
		}
		bestWord := ""
		bestDist := maxD + 1
		for w := range vocab {
			d := levenshteinMax(qt, w, maxD)
			if d <= maxD && (d < bestDist || (d == bestDist && len(w) > 0 && w[0] == qt[0])) {
				bestDist = d
				bestWord = w
			}
		}
		if bestWord != "" && bestWord != qt {
			corrected[i] = bestWord
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return strings.Join(corrected, " ")
}

func (s *Server) handleAPISearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	exact := r.URL.Query().Get("exact") == "1"
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"query":   "",
			"results": []GlobalSearchResult{},
		})
		return
	}

	candidates := s.collectGlobalSearchCandidates(r.Context(), q)
	results := runCandidateSearch(q, candidates)
	correctedQuery := ""

	if !exact {
		if cand := autocorrectSearchQuery(q, candidates); cand != "" {
			corrResults := runCandidateSearch(cand, candidates)
			if len(corrResults) > 0 && (len(results) == 0 || len(corrResults) > len(results) || corrResults[0].Score > results[0].Score) {
				correctedQuery = cand
				results = corrResults
			}
		}
	}
	if results == nil {
		results = []GlobalSearchResult{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"query":           q,
		"corrected_query": correctedQuery,
		"results":         results,
	})
}
