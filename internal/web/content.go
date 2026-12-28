// content.go handles Ark's Library scanning/icons, Kiwix Catalog, Offline Maps viewer & pins,
// Field Guide (Remedy & Triage), and Calculators (/tools).
// LAN Drop, OPDS, and Global Search live in content_landrop.go, content_opds.go, and content_search.go.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"ark/internal/fieldguide"
	"ark/internal/jobs"
	"ark/internal/kiwix"
	"ark/internal/storage"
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
	Color     string  `json:"color"`
	Icon      string  `json:"icon"`
	Note      string  `json:"note"`
	CreatedAt string  `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Library Disk Manager (/library)
// ---------------------------------------------------------------------------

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
	isAddedMedia := strings.HasPrefix(low, "media/library/")
	if isAddedMedia {
		if !s.isAdminRequest(r) {
			http.Error(w, "Forbidden: admin or host access required", http.StatusForbidden)
			return
		}
	} else if !isLocalRequest(r) {
		http.Error(w, "Forbidden: host access required", http.StatusForbidden)
		return
	}
	allowedPrefix := strings.HasPrefix(low, "zim/") ||
		strings.HasPrefix(low, "maps/") ||
		strings.HasPrefix(low, "media/") ||
		low == "druglabels/druglabels.db"
	if !allowedPrefix || strings.Contains(low, "/.icons/") || strings.Contains(low, "/.index/") || low == "zim/library.xml" {
		redirectWithQuery(w, r, redirectBase, "err", "Only downloaded content files can be deleted here")
		return
	}

	absData, _ := filepath.Abs(s.dataDir)
	targetPath := filepath.Clean(filepath.Join(absData, filepath.FromSlash(cleanSlash)))
	if !strings.HasPrefix(targetPath, absData+string(filepath.Separator)) {
		redirectWithQuery(w, r, redirectBase, "err", "Path outside ArkData denied")
		return
	}
	if isAddedMedia {
		if info, err := os.Stat(targetPath); err == nil && info.IsDir() {
			_ = os.RemoveAll(targetPath)
			redirectURL := redirectBase
			if parent := strings.TrimSpace(r.FormValue("return_dir")); parent != "" {
				if cleanParent, ok := cleanMediaLibraryRel(parent); ok {
					redirectURL = "/library?dir=" + url.QueryEscape(cleanParent)
				}
			}
			redirectWithQuery(w, r, redirectURL, "msg", "Deleted folder "+filepath.Base(targetPath))
			return
		}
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
		_ = os.Remove(filepath.Join(s.dataDir, "zim", ".index", stem+".titles"))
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
			color TEXT NOT NULL DEFAULT '',
			icon TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`)
	_, _ = s.db.Exec(`ALTER TABLE map_markers ADD COLUMN color TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE map_markers ADD COLUMN icon TEXT NOT NULL DEFAULT ''`)
}

func sanitizePinColor(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) != 7 || s[0] != '#' {
		return ""
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return ""
		}
	}
	return strings.ToUpper(s)
}

func sanitizePinIcon(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pin", "water", "shelter", "medical", "supply", "radio", "star", "warning":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "pin"
	}
}

func (s *Server) listMapPins() []MapPinView {
	if s.db == nil {
		return nil
	}
	s.ensureMapMarkersTable()
	rows, err := s.db.Query(`SELECT id, title, lat, lng, category, COALESCE(color, ''), COALESCE(icon, ''), note, COALESCE(created_at, '') FROM map_markers ORDER BY rowid DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var pins []MapPinView
	for rows.Next() {
		var p MapPinView
		if err := rows.Scan(&p.ID, &p.Title, &p.Lat, &p.Lng, &p.Category, &p.Color, &p.Icon, &p.Note, &p.CreatedAt); err == nil {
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
		color := sanitizePinColor(r.FormValue("color"))
		icon := sanitizePinIcon(r.FormValue("icon"))
		note := strings.TrimSpace(r.FormValue("note"))
		if len(note) > 1000 {
			note = note[:1000]
		}
		if s.db != nil {
			s.ensureMapMarkersTable()
			_, _ = s.db.Exec(`INSERT INTO map_markers (id, title, lat, lng, category, color, icon, note) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				"pin-"+randomHex(8), title, lat, lng, cat, color, icon, note)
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

			previewKind, previewURL := "", ""
			if strings.HasPrefix(subDir, "media/") {
				if k, _ := classifyMediaKind(name); k == "image" || k == "video" || k == "text" {
					previewKind = k
					previewURL = buildMediaRawURL(strings.TrimPrefix(relPath, "media/"))
				}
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
				PreviewKind: previewKind,
				PreviewURL:  previewURL,
			})
		}
	}

	scanDir("zim", "ZIM", "/a/kiwix/")
	scanDir("media/docs", "Documents", "/media/docs/")
	scanDir("media/video", "Video", "/media/video/")
	scanDir("media/music", "Music", "/media/music/")
	items = append(items, s.scanMediaLibraryDir("", queryFilter, catFilter)...)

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
						if tu, perr := url.Parse(thumb); perr == nil && (tu.Scheme == "http" || tu.Scheme == "https") && tu.Host != "" {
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
	case strings.EqualFold(category, "Folder"):
		// Classic Windows manila folder (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M5 13a2 2 0 0 1 2-2h11l4 5h19a2 2 0 0 1 2 2v19a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2z" fill="#D9A12B"/><path d="M5 19h38v18a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2z" fill="#F5CB54"/><path d="M5 19h38v2H5z" fill="#FCE085"/></svg>`
	case strings.EqualFold(category, "Image"):
		// Classic Windows picture sheet (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M9 5h21l10 10v28H9z" fill="#94A3B8"/><path d="M11 7h18l9 9v25H11z" fill="#F8FAFC"/><path d="M29 7l9 9h-9z" fill="#CBD5E1"/><rect x="13" y="18" width="23" height="20" fill="#7CC4F5"/><circle cx="20" cy="24" r="2.8" fill="#F7CE46"/><path d="M13 38l8-9 5.5 6 4-4.5 5.5 7.5z" fill="#4E9A47"/><path d="M13 38l8-9 3.2 3.5-5.7 5.5z" fill="#6BB863"/></svg>`
	case strings.EqualFold(category, "Video"):
		// Classic Windows filmstrip/media reel (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><rect x="6" y="10" width="36" height="28" rx="2" fill="#2E4C6B"/><rect x="9" y="13" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="9" y="22" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="9" y="31" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="35" y="13" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="35" y="22" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="35" y="31" width="4" height="4" rx="0.5" fill="#E8EEF5"/><rect x="15" y="13" width="18" height="22" fill="#446E96"/><polygon points="21,18.5 30,24 21,29.5" fill="#F8FAFC"/></svg>`
	case strings.EqualFold(category, "Music"):
		// Classic Windows music note (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M19 32V12l19-4v20h-4V13l-11 2.4V32z" fill="#2B72B8"/><ellipse cx="14.5" cy="34" rx="6" ry="4.5" fill="#2B72B8"/><ellipse cx="33.5" cy="30" rx="6" ry="4.5" fill="#1F5A96"/><path d="M19 12l19-4v4l-19 4z" fill="#5CA3E6"/></svg>`
	case strings.EqualFold(category, "Documents"):
		// Classic Windows text/document sheet (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M9 5h21l10 10v28H9z" fill="#94A3B8"/><path d="M11 7h18l9 9v25H11z" fill="#F8FAFC"/><path d="M29 7l9 9h-9z" fill="#CBD5E1"/><rect x="15" y="21" width="19" height="2.4" fill="#4F81BD"/><rect x="15" y="26.5" width="19" height="2.2" fill="#94A3B8"/><rect x="15" y="31.5" width="19" height="2.2" fill="#94A3B8"/><rect x="15" y="36.5" width="13" height="2.2" fill="#94A3B8"/></svg>`
	case strings.EqualFold(category, "ZIM"):
		// Classic hardcover encyclopedia/book icon (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M11 9a3 3 0 0 1 3-3h23v34H14a3 3 0 0 1-3-3z" fill="#355C4B"/><path d="M14 34h23v6H14a3 3 0 0 1-3-3 3 3 0 0 1 3-3z" fill="#EFEAE0"/><rect x="11" y="6" width="5" height="34" rx="1" fill="#233F33"/><path d="M27 6h5v16l-2.5-2-2.5 2z" fill="#C25E28"/></svg>`
	default:
		// Classic Windows blank/unknown file sheet (transparent, borderless)
		return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48"><path d="M9 5h21l10 10v28H9z" fill="#94A3B8"/><path d="M11 7h18l9 9v25H11z" fill="#F8FAFC"/><path d="M29 7l9 9h-9z" fill="#CBD5E1"/></svg>`
	}
}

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
// Offline SRTM .hgt Elevation Lookup (/api/maps/elevation)
// ---------------------------------------------------------------------------

func readSRTMElevation(elevDir string, lat, lng float64) (float64, bool) {
	if elevDir == "" || lat < -60 || lat > 60 || lng < -180 || lng > 180 {
		return 0, false
	}
	latFloor := int(math.Floor(lat))
	lngFloor := int(math.Floor(lng))
	ns := "N"
	latIdx := latFloor
	if latFloor < 0 {
		ns = "S"
		latIdx = -latFloor
	}
	ew := "E"
	lngIdx := lngFloor
	if lngFloor < 0 {
		ew = "W"
		lngIdx = -lngFloor
	}
	path := filepath.Join(elevDir, fmt.Sprintf("%s%02d%s%03d.hgt", ns, latIdx, ew, lngIdx))
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, false
	}
	var dim int
	switch fi.Size() {
	case 3601 * 3601 * 2:
		dim = 3601 // SRTM1 (1 arcsec)
	case 1201 * 1201 * 2:
		dim = 1201 // SRTM3 (3 arcsec)
	default:
		return 0, false
	}
	rowF := (float64(latFloor+1) - lat) * float64(dim-1)
	colF := (lng - float64(lngFloor)) * float64(dim-1)
	r0 := int(math.Floor(rowF))
	c0 := int(math.Floor(colF))
	if r0 < 0 {
		r0 = 0
	} else if r0 >= dim-1 {
		r0 = dim - 2
	}
	if c0 < 0 {
		c0 = 0
	} else if c0 >= dim-1 {
		c0 = dim - 2
	}
	readSample := func(row, col int) (float64, bool) {
		var buf [2]byte
		off := int64(row*dim+col) * 2
		if _, rerr := f.ReadAt(buf[:], off); rerr != nil {
			return 0, false
		}
		v := int16(uint16(buf[0])<<8 | uint16(buf[1]))
		if v == -32768 {
			return 0, false
		}
		return float64(v), true
	}
	v00, ok00 := readSample(r0, c0)
	v01, ok01 := readSample(r0, c0+1)
	v10, ok10 := readSample(r0+1, c0)
	v11, ok11 := readSample(r0+1, c0+1)
	if !ok00 {
		return 0, false
	}
	if !ok01 {
		v01 = v00
	}
	if !ok10 {
		v10 = v00
	}
	if !ok11 {
		v11 = v00
	}
	dr := rowF - float64(r0)
	dc := colF - float64(c0)
	top := v00*(1-dc) + v01*dc
	bot := v10*(1-dc) + v11*dc
	return top*(1-dr) + bot*dr, true
}

func (s *Server) handleAPIMapsElevation(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		Points [][2]float64 `json:"points"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Points) > 200 {
		body.Points = body.Points[:200]
	}
	elevDir := filepath.Join(s.dataDir, "maps", "elevation")
	elevs := make([]*float64, len(body.Points))
	hasDEM := false
	for i, pt := range body.Points {
		if v, ok := readSRTMElevation(elevDir, pt[0], pt[1]); ok {
			rounded := math.Round(v*10) / 10
			elevs[i] = &rounded
			hasDEM = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"has_dem":    hasDEM,
		"elevations": elevs,
	})
}

// ---------------------------------------------------------------------------
// Feature #41: Local Bulletin Board / LAN Drop (/lan-drop)
// ---------------------------------------------------------------------------
